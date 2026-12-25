package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// ESPHome native API message types, from aioesphomeapi's api.proto.
const (
	msgHelloRequest           = 1
	msgHelloResponse          = 2
	msgAuthRequest            = 3
	msgAuthResponse           = 4
	msgDisconnectRequest      = 5
	msgDisconnectResponse     = 6
	msgPingRequest            = 7
	msgPingResponse           = 8
	msgDeviceInfoRequest      = 9
	msgDeviceInfoResponse     = 10
	msgListEntitiesRequest    = 11
	msgListEntitiesLight      = 15
	msgListEntitiesSensor     = 16
	msgListEntitiesTextSensor = 18
	msgListEntitiesSwitch     = 17
	msgListEntitiesDone       = 19
	msgLightState             = 24
	msgSensorState            = 25
	msgTextSensorState        = 27
	msgSwitchState            = 26
	msgLightCommand           = 32
	msgSwitchCommand          = 33
	msgListEntitiesNumber     = 49
	msgNumberState            = 50
	msgNumberCommand          = 51
	msgListEntitiesButton     = 61
	msgButtonCommand          = 62
	msgListEntitiesEvent      = 107
	msgEvent                  = 108
	msgSubscribeStates        = 20
	msgSubscribeLogs          = 28
	msgSubscribeServices      = 34
	msgSubscribeHAStates      = 38
	msgGetTimeRequest         = 36
	msgGetTimeResponse        = 37
	msgSubscribeVoice         = 89
	msgVoiceRequest           = 90
	msgVoiceResponse          = 91
	msgVoiceEvent             = 92
	msgVoiceAudio             = 106
	msgAnnounceRequest        = 119
	msgVoiceConfigRequest     = 121
	msgVoiceConfigResponse    = 122
	msgVoiceSetConfig         = 123
)

// Voice assistant feature flags announced in DeviceInfoResponse.
const (
	featureVoiceAssistant    = 1 << 0
	featureAPIAudio          = 1 << 2
	featureTimers            = 1 << 3
	featureAnnounce          = 1 << 4
	featureStartConversation = 1 << 5
)

// Flag in SubscribeVoiceAssistantRequest: the server wants audio over the API.
const subscribeAPIAudio = 1 << 2

const (
	apiVersionMajor = 1
	apiVersionMinor = 10
	readTimeout     = 3 * time.Minute
)

type deviceConfig struct {
	name         string
	friendlyName string
	macAddress   string
	model        string
	version      string
	serverInfo   string
}

// satellite is the ESPHome-API server side of the voice satellite. At most one
// client (Home Assistant) is subscribed to the voice assistant at a time.
type satellite struct {
	cfg       deviceConfig
	plat      platform
	mic       *micHub
	detectors *detectors
	ring      *ringDriver
	light     *lightController
	session   *ringClaim // what a voice session shows on the ring
	notice    *ringClaim // a short answer to something the user did
	timers    *timerSet
	chimes    *chimePlayer

	wakeCount atomic.Uint32 // wake-ups that detectors reported since the start
	texts     lastTexts

	// onVolume and musicLevel connect the satellite to a music player, if any.
	onVolume   func(volume int)
	musicLevel func(level float64)
	store      *stateStore
	entities   []entity
	log        *log.Logger

	mu       sync.Mutex
	active   *clientConn              // subscribed client, nil when none
	current  *activeSession           // the running voice session, nil when idle
	watching map[*clientConn]struct{} // clients that subscribed to entity states
}

func newSatellite(cfg deviceConfig, plat platform, mic *micHub, dets *detectors, ring *ringDriver, store *stateStore, logger *log.Logger) *satellite {
	s := &satellite{cfg: cfg, plat: plat, mic: mic, detectors: dets, ring: ring, store: store, log: logger, watching: map[*clientConn]struct{}{}}
	s.light = newLightController(ring.Claim(ringBase), ring.Patterns)
	s.session = ring.Claim(ringSession)
	s.notice = ring.Claim(ringNotice)
	s.timers = newTimerSet(ring.Claim(ringTimer), logger, time.Now)
	s.timers.duck = s.setMusicLevel
	s.chimes = newChimePlayer(logger)
	s.entities = s.buildEntities()
	return s
}

// serve accepts API clients until the listener is closed.
func (s *satellite) serve(ln net.Listener) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("accept api client: %w", err)
		}
		go s.handle(conn)
	}
}

func (s *satellite) handle(conn net.Conn) {
	c := &clientConn{conn: conn, sat: s}
	defer func() {
		s.endSessionOf(c)
		s.clearActive(c)
		s.removeWatcher(c)
		conn.Close()
	}()
	s.log.Printf("api: client connected from %s", conn.RemoteAddr())
	r := bufio.NewReader(conn)
	for {
		if err := conn.SetReadDeadline(time.Now().Add(readTimeout)); err != nil {
			s.log.Printf("api: set deadline: %v", err)
			return
		}
		typ, payload, err := readFrame(r)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				s.log.Printf("api: client %s: %v", conn.RemoteAddr(), err)
			}
			return
		}
		done, err := c.dispatch(typ, payload)
		if err != nil {
			s.log.Printf("api: message %d: %v", typ, err)
			return
		}
		if done {
			return
		}
	}
}

func (s *satellite) setActive(c *clientConn) {
	s.mu.Lock()
	s.active = c
	s.mu.Unlock()
	s.log.Printf("api: voice assistant subscribed by %s", c.conn.RemoteAddr())
}

func (s *satellite) clearActive(c *clientConn) {
	s.mu.Lock()
	if s.active == c {
		s.active = nil
		s.log.Printf("api: voice assistant unsubscribed")
	}
	s.mu.Unlock()
}

func (s *satellite) activeClient() *clientConn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active
}

// clientConn is one connection from Home Assistant.
type clientConn struct {
	conn net.Conn
	sat  *satellite

	wmu sync.Mutex // serialises writes

	smu  sync.Mutex
	sess *voiceSession // running voice session, nil when idle
}

func (c *clientConn) send(msgType int, w *pbWriter) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	var payload []byte
	if w != nil {
		payload = w.buf
	}
	return writeFrame(c.conn, msgType, payload)
}

// dispatch handles one incoming message. done reports that the connection
// should be closed.
func (c *clientConn) dispatch(typ int, payload []byte) (done bool, err error) {
	switch typ {
	case msgHelloRequest:
		var w pbWriter
		w.uvarint(1, apiVersionMajor)
		w.uvarint(2, apiVersionMinor)
		w.str(3, c.sat.cfg.serverInfo)
		w.str(4, c.sat.cfg.name)
		return false, c.send(msgHelloResponse, &w)
	case msgAuthRequest:
		return false, c.send(msgAuthResponse, nil) // no password configured
	case msgDeviceInfoRequest:
		return false, c.send(msgDeviceInfoResponse, c.deviceInfo())
	case msgListEntitiesRequest:
		if err := c.listEntities(); err != nil {
			return false, err
		}
		return false, c.send(msgListEntitiesDone, nil)
	case msgPingRequest:
		return false, c.send(msgPingResponse, nil)
	case msgDisconnectRequest:
		return true, c.send(msgDisconnectResponse, nil)
	case msgSubscribeStates:
		return false, c.subscribeStates()
	case msgSwitchCommand, msgNumberCommand, msgButtonCommand, msgLightCommand:
		return false, c.entityCommand(typ, payload)
	case msgSubscribeLogs, msgSubscribeServices, msgSubscribeHAStates:
		return false, nil // nothing to report
	case msgSubscribeVoice:
		return false, c.subscribeVoice(payload)
	case msgVoiceConfigRequest:
		return false, c.sendVoiceConfig()
	case msgVoiceSetConfig:
		return false, c.setVoiceConfig(payload)
	case msgAnnounceRequest:
		return false, c.announce(payload)
	case msgTimerEvent:
		return false, c.sat.timers.handle(payload)
	case msgGetTimeResponse:
		return false, c.setClockFrom(payload)
	case msgVoiceResponse:
		return false, c.deliverResponse(payload)
	case msgVoiceEvent:
		return false, c.deliverEvent(payload)
	default:
		c.sat.log.Printf("api: ignoring unhandled message type %d (%d bytes)", typ, len(payload))
		return false, nil
	}
}

func (c *clientConn) deviceInfo() *pbWriter {
	cfg := c.sat.cfg
	var w pbWriter
	w.str(2, cfg.name)
	w.str(3, cfg.macAddress)
	w.str(4, cfg.version)
	w.str(5, "unknown")
	w.str(6, cfg.model)
	w.str(12, "Amazon")
	w.str(13, cfg.friendlyName)
	w.uvarint(17, featureVoiceAssistant|featureAPIAudio|featureTimers|featureAnnounce|featureStartConversation)
	return &w
}

func (c *clientConn) subscribeVoice(payload []byte) error {
	m, err := parseMessage(payload)
	if err != nil {
		return fmt.Errorf("parse voice subscription: %w", err)
	}
	if !m.boolean(1) {
		c.sat.clearActive(c)
		return nil
	}
	if m.uvarint(2)&subscribeAPIAudio == 0 {
		c.sat.log.Printf("api: client wants UDP audio, which is not supported; ignoring subscription")
		return nil
	}
	c.sat.setActive(c)
	// The clock is needed to validate the https certificate of the answer.
	return c.send(msgGetTimeRequest, nil)
}

const clockTolerance = 5 * time.Second

func (c *clientConn) setClockFrom(payload []byte) error {
	m, err := parseMessage(payload)
	if err != nil {
		return fmt.Errorf("parse time response: %w", err)
	}
	now := time.Unix(int64(m.uvarint(1)), 0)
	if d := time.Since(now); d < clockTolerance && d > -clockTolerance {
		return nil
	}
	if err := c.sat.plat.SetClock(now); err != nil {
		c.sat.log.Printf("clock: %v", err)
		return nil
	}
	c.sat.log.Printf("clock: set to %s", now.UTC().Format(time.RFC3339))
	return nil
}
