package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Voice assistant events (VoiceAssistantEvent in api.proto) sent by Home
// Assistant while a pipeline runs.
const (
	evError        = 0
	evRunStart     = 1
	evRunEnd       = 2
	evSTTStart     = 3
	evSTTEnd       = 4
	evIntentStart  = 5
	evIntentEnd    = 6
	evTTSStart     = 7
	evTTSEnd       = 8
	evSTTVADStart  = 11
	evSTTVADEnd    = 12
	evWakeRejected = 13
)

const (
	msgVoiceAnnounceFinished = 120

	audioChunkBytes  = 1024
	responseTimeout  = 5 * time.Second
	interruptTimeout = 3 * time.Second
	sessionTimeout   = 60 * time.Second

	ledListening = "zzz_comets"
	ledThinking  = "alexa_thinking"
	ledSpeaking  = "active-talking"
	ledError     = "error"
	ledOff       = "off"

	errNoSpeech = "stt-no-text-recognized" // Home Assistant's error code for a turn without speech
)

var (
	errNoClient  = errors.New("no Home Assistant client subscribed to the voice assistant")
	errVoiceBusy = errors.New("a voice session is already running")
)

type voiceEvent struct {
	typ  uint32
	data map[string]string
}

type voiceResponse struct {
	port   uint32
	failed bool
}

// voiceSession carries what Home Assistant sends back for one request.
type voiceSession struct {
	responses chan voiceResponse
	events    chan voiceEvent

	amu   sync.Mutex // guards ended and the audio frames sent to Home Assistant
	ended bool       // the end-of-audio marker has been sent
}

func (c *clientConn) beginSession() (*voiceSession, error) {
	c.smu.Lock()
	defer c.smu.Unlock()
	if c.sess != nil {
		return nil, errVoiceBusy
	}
	c.sess = &voiceSession{
		responses: make(chan voiceResponse, 1),
		events:    make(chan voiceEvent, 32),
	}
	return c.sess, nil
}

func (c *clientConn) endSession(s *voiceSession) {
	c.smu.Lock()
	if c.sess == s {
		c.sess = nil
	}
	c.smu.Unlock()
}

func (c *clientConn) session() *voiceSession {
	c.smu.Lock()
	defer c.smu.Unlock()
	return c.sess
}

func (c *clientConn) deliverResponse(payload []byte) error {
	m, err := parseMessage(payload)
	if err != nil {
		return fmt.Errorf("parse voice response: %w", err)
	}
	s := c.session()
	if s == nil {
		c.sat.log.Printf("voice: response without running session ignored")
		return nil
	}
	select {
	case s.responses <- voiceResponse{port: uint32(m.uvarint(1)), failed: m.boolean(2)}:
	default:
	}
	return nil
}

func (c *clientConn) deliverEvent(payload []byte) error {
	fields, err := parseFields(payload)
	if err != nil {
		return fmt.Errorf("parse voice event: %w", err)
	}
	ev := voiceEvent{data: map[string]string{}}
	for _, f := range fields {
		switch f.num {
		case 1:
			ev.typ = uint32(f.u)
		case 2:
			d, err := parseMessage(f.b)
			if err != nil {
				return fmt.Errorf("parse voice event data: %w", err)
			}
			ev.data[d.str(1)] = d.str(2)
		}
	}
	s := c.session()
	if s == nil {
		c.sat.log.Printf("voice: event %d without running session ignored", ev.typ)
		return nil
	}
	select {
	case s.events <- ev:
	default:
		c.sat.log.Printf("voice: event queue full, dropping event %d", ev.typ)
	}
	return nil
}

// sendVoiceStart asks Home Assistant to start a pipeline. A non-empty
// conversationID continues the conversation of the previous turn.
func (c *clientConn) sendVoiceStart(phrase, conversationID string) error {
	var settings pbWriter
	settings.float32(3, 1.0) // volume_multiplier
	var w pbWriter
	w.boolean(1, true) // start
	if conversationID != "" {
		w.str(2, conversationID)
	}
	w.message(4, &settings)
	w.str(5, phrase)
	return c.send(msgVoiceRequest, &w)
}

func (c *clientConn) sendAudio(data []byte, end bool) error {
	var w pbWriter
	w.bytes(1, data)
	w.boolean(2, end)
	return c.send(msgVoiceAudio, &w)
}

func (c *clientConn) sendAnnounceFinished(success bool) error {
	var w pbWriter
	w.boolean(1, success)
	return c.send(msgVoiceAnnounceFinished, &w)
}

// sendAudioChunk forwards microphone data unless the audio already ended.
func (c *clientConn) sendAudioChunk(s *voiceSession, data []byte) error {
	s.amu.Lock()
	defer s.amu.Unlock()
	if s.ended {
		return nil
	}
	return c.sendAudio(data, false)
}

// endAudio sends the end marker exactly once; later chunks are dropped.
func (c *clientConn) endAudio(s *voiceSession) error {
	s.amu.Lock()
	defer s.amu.Unlock()
	if s.ended {
		return nil
	}
	s.ended = true
	return c.sendAudio(nil, true)
}

// streamAudio forwards microphone audio to Home Assistant until the source
// ends or the audio was ended elsewhere (see endAudio).
func (c *clientConn) streamAudio(s *voiceSession, audio io.Reader) error {
	buf := make([]byte, audioChunkBytes)
	for {
		n, err := audio.Read(buf)
		if n > 0 {
			if serr := c.sendAudioChunk(s, buf[:n]); serr != nil {
				return serr
			}
		}
		if err != nil {
			if serr := c.endAudio(s); serr != nil {
				return serr
			}
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe) {
				return nil
			}
			return fmt.Errorf("read microphone audio: %w", err)
		}
	}
}

// activeSession is the voice session that is running.
type activeSession struct {
	client   *clientConn // the connection to Home Assistant that the session uses
	cancel   context.CancelFunc
	done     chan struct{} // closed when the session has completely ended
	speaking atomic.Bool   // the answer is being prepared or spoken: a new wake-up may interrupt it

	conversation string // the conversation this turn continues, empty for a first turn
	followUp     string // set by the answer: the conversation to continue with another turn
}

// startVoice claims the voice session slot. While a session is only
// listening or thinking a new one is refused; once the answer is being
// spoken it is interrupted and the new one starts after it has ended.
func (s *satellite) startVoice() (*clientConn, *activeSession, context.Context, error) {
	s.timers.stopRinging() // whoever speaks to the device has heard the alarm
	s.mu.Lock()
	if s.active == nil {
		s.mu.Unlock()
		return nil, nil, nil, errNoClient
	}
	if cur := s.current; cur != nil {
		if !cur.speaking.Load() {
			s.mu.Unlock()
			return nil, nil, nil, errVoiceBusy
		}
		cur.cancel()
		s.mu.Unlock()
		select {
		case <-cur.done:
		case <-time.After(interruptTimeout):
			return nil, nil, nil, errors.New("the running voice session did not stop")
		}
		s.mu.Lock()
		if s.current != nil || s.active == nil {
			s.mu.Unlock()
			return nil, nil, nil, errVoiceBusy
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := s.active
	a := &activeSession{client: c, cancel: cancel, done: make(chan struct{})}
	s.current = a
	s.mu.Unlock()
	return c, a, ctx, nil
}

// stopVoice cancels the running voice session, if there is one, whatever
// state it is in, and reports whether it did.
func (s *satellite) stopVoice() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current == nil {
		return false
	}
	s.current.cancel()
	return true
}

// endSessionOf stops the voice session that uses the connection c, which is
// gone: it could not receive any more events.
func (s *satellite) endSessionOf(c *clientConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current != nil && s.current.client == c {
		s.current.cancel()
	}
}

func (s *satellite) finishVoice(a *activeSession) {
	s.mu.Lock()
	if s.current == a {
		s.current = nil
	}
	s.mu.Unlock()
	a.cancel()
	close(a.done)
}

// runVoice handles one turn of a conversation: it asks Home Assistant to
// start a pipeline, streams the microphone audio, follows the events and
// plays the spoken answer. It closes audio before returning and returns
// context.Canceled when a later wake-up interrupted it. A non-empty
// followUp is the conversation that Home Assistant wants to continue: the
// caller runs another turn with it, without a wake word.
func (s *satellite) runVoice(audio io.ReadCloser, phrase, conversationID string) (followUp string, err error) {
	defer audio.Close()
	c, active, ctx, err := s.startVoice()
	if err != nil {
		return "", err
	}
	active.conversation = conversationID
	// registered first, so that it runs last: a session that waits for this
	// one starts only when everything here is cleaned up
	defer s.finishVoice(active)
	s.setMusicLevel(duckListening)
	defer s.setMusicLevel(1)
	sess, err := c.beginSession()
	if err != nil {
		return "", err
	}
	s.chimes.play(chimeWake)
	defer c.endSession(sess)
	defer s.setLED(ledOff)

	s.setLED(ledListening)
	if err := c.sendVoiceStart(phrase, conversationID); err != nil {
		return "", fmt.Errorf("start voice pipeline: %w", err)
	}
	select {
	case resp := <-sess.responses:
		if resp.failed {
			return "", errors.New("home assistant refused to start the voice pipeline")
		}
		if resp.port != 0 {
			return "", fmt.Errorf("home assistant asked for UDP audio on port %d, which is not supported", resp.port)
		}
	case <-time.After(responseTimeout):
		return "", errors.New("home assistant did not answer the voice start request")
	case <-ctx.Done():
		return "", ctx.Err()
	}

	stop := make(chan struct{})
	var stopOnce sync.Once
	stopAudio := func() { stopOnce.Do(func() { close(stop) }) }
	audioDone := make(chan error, 1)
	go func() { audioDone <- c.streamAudio(sess, audio) }()
	go func() {
		<-stop
		if err := c.endAudio(sess); err != nil {
			s.log.Printf("voice: end audio: %v", err)
		}
	}()
	defer func() {
		stopAudio()
		audio.Close() // unblocks a pending read
		if err := <-audioDone; err != nil {
			s.log.Printf("voice: audio stream: %v", err)
		}
	}()

	if err := s.followEvents(ctx, c, sess, active, stopAudio); err != nil {
		return "", err
	}
	if ctx.Err() != nil { // interrupted while the answer played: the new session replaces this one
		return "", ctx.Err()
	}
	return active.followUp, nil
}

func (s *satellite) followEvents(ctx context.Context, c *clientConn, sess *voiceSession, active *activeSession, stopAudio func()) error {
	timeout := time.NewTimer(sessionTimeout)
	defer timeout.Stop()
	started := false
	for {
		select {
		case ev := <-sess.events:
			// Events that were still on their way from an interrupted
			// session must not end this one: its own start is RUN_START.
			if !started {
				if ev.typ == evRunStart {
					started = true
				} else if ev.typ != evError {
					s.log.Printf("voice: event %d before the run started ignored", ev.typ)
					continue
				}
			}
			done, err := s.handleEvent(ctx, c, active, ev, stopAudio)
			if err != nil || done {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		case <-timeout.C:
			return errors.New("voice session timed out")
		}
	}
}

// handleEvent reports done when the pipeline run has ended.
func (s *satellite) handleEvent(ctx context.Context, c *clientConn, active *activeSession, ev voiceEvent, stopAudio func()) (done bool, err error) {
	s.log.Printf("voice: event %d %v", ev.typ, ev.data)
	switch ev.typ {
	case evRunStart:
		s.log.Printf("voice: pipeline started")
	case evSTTVADEnd:
		s.log.Printf("voice: end of speech detected")
		stopAudio()
	case evSTTEnd:
		s.log.Printf("voice: heard %q", ev.data["text"])
		s.texts.setHeard(ev.data["text"])
		s.publishKey(lastHeardEntityKey)
		s.setLED(ledThinking)
	case evIntentEnd:
		s.log.Printf("voice: answer %q", ev.data["speech"])
		s.texts.setAnswer(ev.data["speech"])
		s.publishKey(lastAnswerEntityKey)
		if ev.data["continue_conversation"] == "1" {
			active.followUp = ev.data["conversation_id"]
		}
	case evWakeRejected:
		s.log.Printf("voice: wake word rejected by home assistant")
	case evTTSStart:
		active.speaking.Store(true)
	case evTTSEnd:
		stopAudio()
		if url := ev.data["url"]; url != "" {
			s.setLED(ledSpeaking)
			s.speak(ctx, c, url)
		} else {
			s.log.Printf("voice: tts end without url: %v", ev.data)
		}
	case evError:
		stopAudio()
		if active.conversation != "" && ev.data["code"] == errNoSpeech {
			s.log.Printf("voice: nobody answered the follow-up question")
			return true, nil
		}
		s.setLED(ledError)
		time.Sleep(time.Second)
		return true, fmt.Errorf("assist error %s: %s", ev.data["code"], ev.data["message"])
	case evRunEnd:
		return true, nil
	}
	return false, nil
}

// speak plays the given URLs and tells Home Assistant when it is finished.
// An interrupted answer is not reported: the new session replaces it.
func (s *satellite) speak(parent context.Context, c *clientConn, urls ...string) {
	s.setMusicLevel(0)
	ctx, cancel := context.WithTimeout(parent, announceTimeout)
	defer cancel()
	err := s.playAll(ctx, urls...)
	if parent.Err() != nil {
		s.log.Printf("voice: answer interrupted")
		return
	}
	success := true
	if err != nil {
		s.log.Printf("voice: play answer: %v", err)
		success = false
	}
	if err := c.sendAnnounceFinished(success); err != nil {
		s.log.Printf("voice: report playback end: %v", err)
	}
}

// duckListening is how loud the music stays while the device listens.
const duckListening = 0.25

// setMusicLevel turns the music of a connected player up or down.
func (s *satellite) setMusicLevel(level float64) {
	if s.musicLevel != nil {
		s.musicLevel(level)
	}
}
