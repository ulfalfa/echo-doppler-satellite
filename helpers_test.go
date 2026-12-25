package main

import (
	"bufio"
	"context"
	"io"
	"log"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type fakePlatform struct {
	mu      sync.Mutex
	played  []string
	paused  int
	resumed int
	playErr error
	clock   []time.Time

	volume          int
	volumeSet       []int
	wifi            int
	restartedSvc    int
	restartedDevice int
	buttonMuted     bool
	buttonErr       error
	micMute         []bool
	playBlock       bool // PlayURL runs until its context ends
	playInterrupted int
}

func (p *fakePlatform) PlayURL(ctx context.Context, url string) error {
	p.mu.Lock()
	p.played = append(p.played, url)
	block, err := p.playBlock, p.playErr
	p.mu.Unlock()
	if block {
		<-ctx.Done()
		p.mu.Lock()
		p.playInterrupted++
		p.mu.Unlock()
		return ctx.Err()
	}
	return err
}

func (p *fakePlatform) PauseMusic() func() {
	p.mu.Lock()
	p.paused++
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		p.resumed++
		p.mu.Unlock()
	}
}

func (p *fakePlatform) snapshot() (played []string, paused, resumed int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.played...), p.paused, p.resumed
}

type frame struct {
	typ     int
	payload []byte
}

// fakeHA is the Home Assistant side of a net.Pipe connected to a satellite.
type fakeHA struct {
	t      *testing.T
	conn   net.Conn
	frames chan frame
}

func newSatelliteForTest(t *testing.T, plat platform) *satellite {
	t.Helper()
	cfg := deviceConfig{name: "echo-test", friendlyName: "Echo Test", macAddress: "AA:BB:CC:DD:EE:FF", model: "test", version: "2026.11.0", serverInfo: "echosat test"}
	store := newStateStore(filepath.Join(t.TempDir(), "state.json"), persistedState{})
	hub := newHubForTest()
	dets, _ := newDetectorsForTest(hub)
	if err := dets.SetActive([]string{"hey_jarvis"}); err != nil {
		t.Fatal(err)
	}
	ring := newRingDriver(&recorder{}, testPatterns, log.New(io.Discard, "", 0))
	leds := &ledHistory{}
	ring.observe = leds.record
	sat := newSatellite(cfg, plat, hub, dets, ring, store, log.New(io.Discard, "", 0))
	testLEDs.Store(sat, leds)
	return sat
}

// connectHA wires a fake Home Assistant to the satellite.
func connectHA(t *testing.T, sat *satellite) *fakeHA {
	t.Helper()
	server, client := net.Pipe()
	go sat.handle(server)
	ha := &fakeHA{t: t, conn: client, frames: make(chan frame, 256)}
	go func() {
		r := bufio.NewReader(client)
		for {
			typ, payload, err := readFrame(r)
			if err != nil {
				close(ha.frames)
				return
			}
			ha.frames <- frame{typ, payload}
		}
	}()
	t.Cleanup(func() { client.Close() })
	return ha
}

func (h *fakeHA) send(typ int, w *pbWriter) {
	h.t.Helper()
	var payload []byte
	if w != nil {
		payload = w.buf
	}
	if err := writeFrame(h.conn, typ, payload); err != nil {
		h.t.Fatalf("send %d: %v", typ, err)
	}
}

func (h *fakeHA) expect(typ int) []byte {
	h.t.Helper()
	select {
	case f, ok := <-h.frames:
		if !ok {
			h.t.Fatalf("connection closed while waiting for message %d", typ)
		}
		if f.typ != typ {
			h.t.Fatalf("got message %d, want %d", f.typ, typ)
		}
		return f.payload
	case <-time.After(3 * time.Second):
		h.t.Fatalf("timeout waiting for message %d", typ)
	}
	return nil
}

func (h *fakeHA) subscribeVoice() {
	h.t.Helper()
	var w pbWriter
	w.boolean(1, true)
	w.uvarint(2, subscribeAPIAudio)
	h.send(msgSubscribeVoice, &w)
	h.expect(msgGetTimeRequest) // a subscription asks Home Assistant for the time
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func eventFrame(typ uint32, kv ...string) *pbWriter {
	var w pbWriter
	w.uvarint(1, uint64(typ))
	for i := 0; i+1 < len(kv); i += 2 {
		var d pbWriter
		d.str(1, kv[i])
		d.str(2, kv[i+1])
		w.message(2, &d)
	}
	return &w
}

func timeAfter() <-chan time.Time { return time.After(3 * time.Second) }

func (p *fakePlatform) SetClock(t time.Time) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clock = append(p.clock, t)
	return nil
}

func (p *fakePlatform) Volume() (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.volume, nil
}

func (p *fakePlatform) SetVolume(percent int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.volume = percent
	p.volumeSet = append(p.volumeSet, percent)
	return nil
}

func (p *fakePlatform) WifiSignal() (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.wifi, nil
}

func (p *fakePlatform) RestartService() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.restartedSvc++
	return nil
}

func (p *fakePlatform) RestartDevice() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.restartedDevice++
	return nil
}

func (p *fakePlatform) MuteButton() (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.buttonMuted, p.buttonErr
}

func (p *fakePlatform) pressMuteButton(muted bool) {
	p.mu.Lock()
	p.buttonMuted = muted
	p.mu.Unlock()
}

func (p *fakePlatform) SetMicMute(muted bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.micMute = append(p.micMute, muted)
	return nil
}

func (p *fakePlatform) micMuteCalls() []bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]bool(nil), p.micMute...)
}

func newHubForTest() *micHub { return newMicHub(log.New(io.Discard, "", 0)) }

var testModels = []wakeWordModel{
	{ID: "alexa", Phrase: "Alexa", Languages: []string{"en"}, Path: "/m/alexa.tflite", Cutoff: 0.90},
	{ID: "hey_jarvis", Phrase: "Hey Jarvis", Languages: []string{"en"}, Path: "/m/hey_jarvis.tflite", Cutoff: 0.97},
	{ID: "hey_mycroft", Phrase: "Hey Mycroft", Languages: []string{"en"}, Path: "/m/hey_mycroft.tflite", Cutoff: 0.95},
	{ID: "okay_nabu", Phrase: "Okay Nabu", Languages: []string{"en"}, Path: "/m/okay_nabu.tflite", Cutoff: 0.97},
}

// detectorStart records one start of a (fake) detector.
type detectorStart struct {
	id     string
	cutoff float64
}

type detectorLog struct {
	mu     sync.Mutex
	starts []detectorStart
}

func (l *detectorLog) snapshot() []detectorStart {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]detectorStart(nil), l.starts...)
}

// newDetectorsForTest returns detectors whose "processes" only record their
// start and run until they are stopped.
func newDetectorsForTest(hub *micHub) (*detectors, *detectorLog) {
	rec := &detectorLog{}
	run := func(ctx context.Context, m wakeWordModel, cutoff float64, audio io.Reader) error {
		rec.mu.Lock()
		rec.starts = append(rec.starts, detectorStart{m.ID, cutoff})
		rec.mu.Unlock()
		<-ctx.Done()
		return ctx.Err()
	}
	return newDetectors(log.New(io.Discard, "", 0), hub, testModels, 2, run), rec
}

// testPatterns are the pattern names the satellite uses or offers in tests.
var testPatterns = mapPatterns{
	"off": {}, "solid_red": {}, "zzz_comets": {}, "zzz_rainbow": {}, "alexa_thinking": {},
	"active-talking": {}, "error": {},
}

// ledHistory records what a voice session showed on the ring.
type ledHistory struct {
	mu       sync.Mutex
	patterns []string
}

func (l *ledHistory) record(p ringPriority, c ringContent) {
	if p != ringSession {
		return
	}
	name := c.pattern
	if c.empty() {
		name = ledOff
	}
	l.mu.Lock()
	l.patterns = append(l.patterns, name)
	l.mu.Unlock()
}

var testLEDs sync.Map // *satellite -> *ledHistory

// sessionLEDs lists the patterns the satellite's voice sessions showed, in order;
// handing the ring back is "off".
func sessionLEDs(sat *satellite) []string {
	v, _ := testLEDs.Load(sat)
	l := v.(*ledHistory)
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.patterns...)
}
