package main

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	sendspinPath    = "/sendspin"
	sendspinVersion = 1
	// suiteAESGCM is the Noise cipher suite that needs nothing beyond the
	// standard library (the other one is ChaCha20-Poly1305).
	suiteAESGCM = "25519_AESGCM_SHA256"
)

// sendspinPlayer is the Echo as a Sendspin client: Music Assistant finds it
// by mDNS (_sendspin._tcp) and opens the connection to it.
type sendspinPlayer struct {
	log      *log.Logger
	identity *ecdh.PrivateKey
	cfg      deviceConfig
	plat     platform
}

// loadIdentity reads the client's static key, or makes a new one: the public
// key is the client's identity towards Music Assistant, so it must survive
// restarts.
func loadIdentity(path string) (*ecdh.PrivateKey, error) {
	curve := ecdh.X25519()
	if raw, err := os.ReadFile(path); err == nil {
		key, err := curve.NewPrivateKey(raw)
		if err != nil {
			return nil, fmt.Errorf("sendspin identity %s is not a valid key (delete it to make a new one): %w", path, err)
		}
		return key, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read sendspin identity %s: %w", path, err)
	}
	key, err := curve.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("make sendspin identity: %w", err)
	}
	if err := writeFileAtomic(path, key.Bytes()); err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, fmt.Errorf("protect sendspin identity %s: %w", path, err)
	}
	return key, nil
}

// clientID is the public key as base64url without padding, 43 characters.
func clientID(key *ecdh.PrivateKey) string {
	return base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes())
}

func (p *sendspinPlayer) serve(ln net.Listener) error {
	mux := http.NewServeMux()
	mux.HandleFunc(sendspinPath, p.handle)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	if err := srv.Serve(ln); err != nil && !errors.Is(err, net.ErrClosed) && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve sendspin: %w", err)
	}
	return nil
}

type sendspinMessage struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

const (
	binaryJSON = 0 // type of a binary message that carries a JSON message

	timeBurstSize     = 8               // time requests per burst, as the specification demands at least
	timeBurstInterval = 5 * time.Second // bursts must start at most 10 s apart
	timeReplyTimeout  = 2 * time.Second
	idleTimeout       = 90 * time.Second
	handshakeTimeout  = 30 * time.Second

	playerLeadTimeMS  = 500
	playerMinBufferMS = 500
	playerBufferBytes = 1 << 20
)

var errSendspinHandshake = errors.New("sendspin handshake failed")

func (p *sendspinPlayer) handle(w http.ResponseWriter, r *http.Request) {
	ws, err := upgradeWebSocket(w, r)
	if err != nil {
		p.log.Printf("sendspin: %s: %v", r.RemoteAddr, err)
		return
	}
	defer ws.conn.Close()
	p.log.Printf("sendspin: connection from %s", ws.RemoteAddr())
	s := &sendspinSession{p: p, ws: ws, start: time.Now(), filter: newTimeFilter(), timeReplies: make(chan timeReply, 4)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.ctx = ctx
	if err := s.handshake(); err != nil {
		p.log.Printf("sendspin: %v", err)
		return
	}
	p.log.Printf("sendspin: encrypted channel to %s established", s.serverID)
	if err := s.run(); err != nil {
		p.log.Printf("sendspin: connection ended: %v", err)
	}
}

// sendspinSession is one connection of Music Assistant to the player.
type sendspinSession struct {
	p     *sendspinPlayer
	ws    *wsConn
	ctx   context.Context
	start time.Time

	serverID string
	send     *noiseCipher
	recv     *noiseCipher
	smu      sync.Mutex // keeps the order of the nonces the order of the writes

	timeReplies chan timeReply

	mu          sync.Mutex
	filter      *timeFilter
	activated   bool
	playerRole  bool
	stateSent   bool
	syncStarted bool
}

type timeReply struct {
	clientTransmitted, serverReceived, serverTransmitted, received int64
}

// micros is our clock for the time filter: microseconds since the connection began.
func (s *sendspinSession) micros() int64 { return time.Since(s.start).Microseconds() }

func (s *sendspinSession) readText(what string) (sendspinMessage, []byte, error) {
	_ = s.ws.conn.SetReadDeadline(time.Now().Add(handshakeTimeout))
	op, data, err := s.ws.ReadMessage()
	if err != nil {
		return sendspinMessage{}, nil, fmt.Errorf("%w: waiting for %s: %v", errSendspinHandshake, what, err)
	}
	if op != wsText {
		return sendspinMessage{}, nil, fmt.Errorf("%w: %s arrived as a binary message", errSendspinHandshake, what)
	}
	var msg sendspinMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		return sendspinMessage{}, nil, fmt.Errorf("%w: %s is not JSON: %v", errSendspinHandshake, what, err)
	}
	return msg, data, nil
}

// handshake runs client/init, server/init and the two Noise messages.
func (s *sendspinSession) handshake() error {
	initBytes, err := json.Marshal(sendspinMessage{Type: "client/init", Payload: mustJSON(map[string]any{
		"client_id": clientID(s.p.identity),
		"version":   sendspinVersion,
		"suite":     suiteAESGCM,
	})})
	if err != nil {
		return fmt.Errorf("encode client/init: %w", err)
	}
	if err := s.ws.WriteMessage(wsText, initBytes); err != nil {
		return err
	}

	msg, serverInitBytes, err := s.readText("server/init")
	if err != nil {
		return err
	}
	if msg.Type == "server/error" {
		return fmt.Errorf("%w: the server refused client/init: %s", errSendspinHandshake, truncate(string(msg.Payload), 200))
	}
	var si struct {
		ServerID string `json:"server_id"`
		Version  int    `json:"version"`
	}
	if msg.Type != "server/init" || json.Unmarshal(msg.Payload, &si) != nil || si.Version != sendspinVersion {
		return fmt.Errorf("%w: unexpected first message %s", errSendspinHandshake, truncate(string(serverInitBytes), 200))
	}
	rsBytes, err := base64.RawURLEncoding.DecodeString(si.ServerID)
	if err != nil {
		return fmt.Errorf("%w: server_id is not base64url: %v", errSendspinHandshake, err)
	}
	rs, err := ecdh.X25519().NewPublicKey(rsBytes)
	if err != nil {
		return fmt.Errorf("%w: server_id is not a Curve25519 key: %v", errSendspinHandshake, err)
	}
	s.serverID = si.ServerID

	hs, _, err := s.readText("the first Noise message")
	if err != nil {
		return err
	}
	var noise struct {
		Data string `json:"data"`
	}
	if hs.Type != "noise/handshake" || json.Unmarshal(hs.Payload, &noise) != nil {
		return fmt.Errorf("%w: expected noise/handshake, got %s", errSendspinHandshake, hs.Type)
	}
	msg1, err := base64.RawURLEncoding.DecodeString(noise.Data)
	if err != nil {
		return fmt.Errorf("%w: noise data is not base64url: %v", errSendspinHandshake, err)
	}

	prologue := append(append([]byte(nil), initBytes...), serverInitBytes...)
	r := newNoiseResponder(prologue, s.p.identity, rs, newEphemeralKey)
	payload, err := r.ReadMessage1(msg1)
	if err != nil {
		return fmt.Errorf("%w: %v", errSendspinHandshake, err)
	}
	var pre struct {
		PSKID       string `json:"psk_id"`
		PSKCategory string `json:"psk_category"`
	}
	if err := json.Unmarshal(payload, &pre); err != nil {
		return fmt.Errorf("%w: the first Noise payload is not JSON: %v", errSendspinHandshake, err)
	}
	// We hold no pairing records yet, so every reference is a lookup miss and
	// the handshake continues with the Sentinel PSK (unpaired session).
	if pre.PSKID != pskID(sentinelPSK()) {
		s.p.log.Printf("sendspin: the server refers to a %q key we do not hold (%s): continuing unpaired", pre.PSKCategory, pre.PSKID)
	}
	msg2, send, recv, err := r.WriteMessage2(sentinelPSK(), []byte("{}"))
	if err != nil {
		return fmt.Errorf("%w: %v", errSendspinHandshake, err)
	}
	reply, err := json.Marshal(sendspinMessage{Type: "noise/handshake", Payload: mustJSON(map[string]string{
		"data": base64.RawURLEncoding.EncodeToString(msg2),
	})})
	if err != nil {
		return fmt.Errorf("encode the second Noise message: %w", err)
	}
	if err := s.ws.WriteMessage(wsText, reply); err != nil {
		return err
	}
	s.send, s.recv = send, recv
	return nil
}

// sendJSON sends an encrypted JSON message.
func (s *sendspinSession) sendJSON(msgType string, payload any) error {
	body, err := json.Marshal(sendspinMessage{Type: msgType, Payload: mustJSON(payload)})
	if err != nil {
		return fmt.Errorf("encode %s: %w", msgType, err)
	}
	s.smu.Lock()
	defer s.smu.Unlock()
	ct, err := s.send.Encrypt(nil, append([]byte{binaryJSON}, body...))
	if err != nil {
		return err
	}
	return s.ws.WriteMessage(wsBinary, ct)
}

// run reads encrypted messages until the connection ends.
func (s *sendspinSession) run() error {
	for {
		_ = s.ws.conn.SetReadDeadline(time.Now().Add(idleTimeout))
		op, data, err := s.ws.ReadMessage()
		if err != nil {
			return err
		}
		received := s.micros()
		if op != wsBinary {
			return errors.New("a text message after the handshake")
		}
		plain, err := s.recv.Decrypt(nil, data)
		if err != nil {
			return err
		}
		if len(plain) == 0 {
			return errors.New("an empty message")
		}
		if plain[0] != binaryJSON {
			s.p.log.Printf("sendspin: binary message type %d (%d bytes) ignored", plain[0], len(plain)-1)
			continue
		}
		var msg sendspinMessage
		if err := json.Unmarshal(plain[1:], &msg); err != nil {
			return fmt.Errorf("a message that is not JSON: %w", err)
		}
		if err := s.dispatch(msg, received); err != nil {
			return err
		}
	}
}

func (s *sendspinSession) dispatch(msg sendspinMessage, received int64) error {
	switch msg.Type {
	case "server/hello":
		s.p.log.Printf("sendspin: server/hello %s", truncate(string(msg.Payload), 300))
		return s.sendHello()
	case "server/activate":
		return s.onActivate(msg.Payload)
	case "server/time":
		var t struct {
			ClientTransmitted int64 `json:"client_transmitted"`
			ServerReceived    int64 `json:"server_received"`
			ServerTransmitted int64 `json:"server_transmitted"`
		}
		if err := json.Unmarshal(msg.Payload, &t); err != nil {
			return fmt.Errorf("server/time: %w", err)
		}
		select {
		case s.timeReplies <- timeReply{t.ClientTransmitted, t.ServerReceived, t.ServerTransmitted, received}:
		default:
		}
	default:
		s.p.log.Printf("sendspin: %s %s", msg.Type, truncate(string(msg.Payload), 300))
	}
	return nil
}

type playerFormat struct {
	Codec      string `json:"codec"`
	Channels   int    `json:"channels"`
	SampleRate int    `json:"sample_rate"`
	BitDepth   int    `json:"bit_depth"`
}

func (s *sendspinSession) sendHello() error {
	cfg := s.p.cfg
	return s.sendJSON("client/hello", map[string]any{
		"name": cfg.friendlyName,
		"device_info": map[string]string{
			"product_name":     cfg.model,
			"manufacturer":     "Amazon",
			"software_version": cfg.serverInfo,
			"mac_address":      strings.ToLower(cfg.macAddress),
		},
		"supported_roles": []string{"player@v1"},
		"player@v1_support": map[string]any{
			"supported_formats": []playerFormat{
				{Codec: "pcm", Channels: 2, SampleRate: 48000, BitDepth: 16},
				{Codec: "pcm", Channels: 2, SampleRate: 44100, BitDepth: 16},
			},
			"buffer_capacity": playerBufferBytes,
		},
		"supported_pair_methods": map[string]any{"pairing_psk": map[string]any{"locations": []string{"operator"}}},
		"unpaired_access":        map[string]any{"enabled": true},
	})
}

func (s *sendspinSession) onActivate(payload json.RawMessage) error {
	var a struct {
		Activities  []string `json:"activities"`
		ActiveRoles []string `json:"active_roles"`
	}
	if err := json.Unmarshal(payload, &a); err != nil {
		return fmt.Errorf("server/activate: %w", err)
	}
	s.p.log.Printf("sendspin: server/activate activities %v roles %v", a.Activities, a.ActiveRoles)
	s.mu.Lock()
	s.activated = true
	if a.ActiveRoles != nil {
		s.playerRole = false
		for _, r := range a.ActiveRoles {
			if r == "player@v1" {
				s.playerRole = true
			}
		}
	}
	startSync := !s.syncStarted
	s.syncStarted = true
	s.mu.Unlock()
	if startSync {
		go s.syncLoop()
	}
	return s.maybeSendState()
}

// syncLoop keeps the clock filter fed with bursts of time requests.
func (s *sendspinSession) syncLoop() {
	for s.ctx.Err() == nil {
		if m, e, added, ok := s.burst(); ok {
			s.mu.Lock()
			s.filter.Update(m, e, added)
			count := s.filter.Count()
			s.mu.Unlock()
			if count == 1 {
				s.p.log.Printf("sendspin: clock measured, offset %d µs, at most %d µs off", m, e)
			}
			if err := s.maybeSendState(); err != nil {
				s.p.log.Printf("sendspin: %v", err)
				return
			}
		}
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(timeBurstInterval):
		}
	}
}

// burst sends timeBurstSize time requests, each after the reply to the
// previous one, and returns the measurement with the lowest error. A burst
// in which a reply is missing is not valid.
func (s *sendspinSession) burst() (measurement, maxError, timeAdded int64, ok bool) {
	best := int64(-1)
	for i := 0; i < timeBurstSize; i++ {
		t1 := s.micros()
		if err := s.sendJSON("client/time", map[string]int64{"client_transmitted": t1}); err != nil {
			return 0, 0, 0, false
		}
		reply, got := s.awaitTimeReply(t1)
		if !got {
			s.p.log.Printf("sendspin: no answer to time request %d of %d", i+1, timeBurstSize)
			return 0, 0, 0, false
		}
		m, e, added := measure(t1, reply.serverReceived, reply.serverTransmitted, reply.received)
		if e > 0 && (best < 0 || e < best) {
			best, measurement, maxError, timeAdded = e, m, e, added
		}
	}
	return measurement, maxError, timeAdded, best > 0
}

func (s *sendspinSession) awaitTimeReply(t1 int64) (timeReply, bool) {
	timeout := time.NewTimer(timeReplyTimeout)
	defer timeout.Stop()
	for {
		select {
		case r := <-s.timeReplies:
			if r.clientTransmitted == t1 {
				return r, true
			}
		case <-timeout.C:
			return timeReply{}, false
		case <-s.ctx.Done():
			return timeReply{}, false
		}
	}
}

// maybeSendState sends the first client/state once the player role is active
// and the clock filter has a measurement: the specification requires both.
func (s *sendspinSession) maybeSendState() error {
	s.mu.Lock()
	ready := s.activated && s.playerRole && s.filter.Count() >= 1 && !s.stateSent
	if ready {
		s.stateSent = true
	}
	s.mu.Unlock()
	if !ready {
		return nil
	}
	player := map[string]any{
		"output_delay_ms":       0,
		"required_lead_time_ms": playerLeadTimeMS,
		"min_buffer_ms":         playerMinBufferMS,
		"supported_commands":    []string{},
	}
	if v, err := s.p.plat.Volume(); err == nil {
		player["volume"] = v
		player["muted"] = false
	}
	s.p.log.Printf("sendspin: sending the first client/state")
	return s.sendJSON("client/state", map[string]any{"available": true, "player": player})
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("encode %T: %v", v, err)) // only called with plain maps
	}
	return b
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
