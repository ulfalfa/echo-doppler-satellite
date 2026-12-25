package main

import (
	"bytes"
	"io"
	"log"
	"sync"
	"testing"
	"time"
)

// fakeSink records what an alarm plays.
type fakeSink struct {
	mu     sync.Mutex
	bytes  int
	closed chan struct{}
	once   sync.Once
}

func (s *fakeSink) Write(b []byte) (int, error) {
	select {
	case <-s.closed:
		return 0, io.ErrClosedPipe
	case <-time.After(2 * time.Millisecond): // a sink that takes its time
	}
	s.mu.Lock()
	s.bytes += len(b)
	s.mu.Unlock()
	return len(b), nil
}

func (s *fakeSink) Close() error { s.once.Do(func() { close(s.closed) }); return nil }

func (s *fakeSink) written() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bytes
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// duckLevels records the music levels a timer set asks for.
type duckLevels struct {
	mu     sync.Mutex
	levels []float64
}

func (d *duckLevels) set(l float64) {
	d.mu.Lock()
	d.levels = append(d.levels, l)
	d.mu.Unlock()
}

func (d *duckLevels) last() (float64, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.levels) == 0 {
		return 0, false
	}
	return d.levels[len(d.levels)-1], true
}

func newTestTimers(t *testing.T) (*timerSet, *clock, *fakeSink, *duckLevels) {
	t.Helper()
	ring := newRingDriver(&recorder{}, testPatterns, log.New(io.Discard, "", 0))
	clk := &clock{t: time.Unix(1_800_000_000, 0)}
	ts := newTimerSet(ring.Claim(ringTimer), log.New(io.Discard, "", 0), clk.now)
	sink := &fakeSink{closed: make(chan struct{})}
	ts.openSink = func(pcmFormat) (pcmSink, error) { return sink, nil }
	levels := &duckLevels{}
	ts.duck = levels.set
	return ts, clk, sink, levels
}

func timerEventPayload(typ uint32, id, name string, total, left uint32, active bool) *pbWriter {
	var w pbWriter
	w.uvarint(1, uint64(typ))
	w.str(2, id)
	w.str(3, name)
	w.uvarint(4, uint64(total))
	w.uvarint(5, uint64(left))
	w.boolean(6, active)
	return &w
}

func lit(f ringFrame) (n int) {
	for _, c := range f {
		if c != (Color{}) {
			n++
		}
	}
	return n
}

func TestCountdownEmptiesWithTheRemainingTime(t *testing.T) {
	ts, clk, _, _ := newTestTimers(t)
	if err := ts.handle(timerEventPayload(timerStarted, "a", "tea", 120, 120, true).buf); err != nil {
		t.Fatal(err)
	}
	f, ok := countdown(ts.timers, clk.now())
	if !ok || lit(f) != ringSegments {
		t.Fatalf("a fresh timer lights %d LEDs, want all %d (ok=%v)", lit(f), ringSegments, ok)
	}
	clk.advance(60 * time.Second)
	f, _ = countdown(ts.timers, clk.now())
	if lit(f) != ringSegments/2 {
		t.Errorf("half the time lights %d LEDs, want %d", lit(f), ringSegments/2)
	}
	if f[0] == (Color{}) || f[ringSegments-1] != (Color{}) {
		t.Errorf("the ring must empty from the end: first %v, last %v", f[0], f[ringSegments-1])
	}
}

func TestCountdownShowsTheTimerThatEndsFirstAndDimsPaused(t *testing.T) {
	ts, clk, _, _ := newTestTimers(t)
	ts.apply(timerStarted, timer{id: "long", total: 600 * time.Second, left: 600 * time.Second, active: true})
	ts.apply(timerStarted, timer{id: "short", total: 60 * time.Second, left: 30 * time.Second, active: true})
	f, _ := countdown(ts.timers, clk.now())
	if lit(f) != ringSegments/2 {
		t.Errorf("lit = %d, want the short timer's %d", lit(f), ringSegments/2)
	}
	ts.apply(timerUpdated, timer{id: "short", total: 60 * time.Second, left: 30 * time.Second, active: false})
	f, _ = countdown(ts.timers, clk.now())
	if lit(f) != ringSegments {
		t.Errorf("a paused timer must give way to a running one: lit = %d", lit(f))
	}
	ts.apply(timerCancelled, timer{id: "long"})
	f, _ = countdown(ts.timers, clk.now())
	if f[0].R >= countdownColor.R/2 {
		t.Errorf("a paused timer must be dim, got %v", f[0])
	}
	clk.advance(time.Hour)
	if r := ts.timers["short"].remaining(clk.now()); r != 30*time.Second {
		t.Errorf("a paused timer keeps its time, remaining = %v", r)
	}
}

func TestCancelRemovesTheTimer(t *testing.T) {
	ts, clk, _, _ := newTestTimers(t)
	ts.apply(timerStarted, timer{id: "a", total: time.Minute, left: time.Minute, active: true})
	ts.apply(timerCancelled, timer{id: "a"})
	if _, ok := countdown(ts.timers, clk.now()); ok {
		t.Error("a cancelled timer is still shown")
	}
}

func TestFinishedTimerRingsUntilStopped(t *testing.T) {
	ts, _, sink, levels := newTestTimers(t)
	ts.apply(timerStarted, timer{id: "a", name: "tea", total: time.Second, left: time.Second, active: true})
	ts.apply(timerFinished, timer{id: "a", name: "tea"})
	waitFor(t, "the alarm to play", func() bool { return sink.written() > 0 })
	if len(ts.timers) != 0 {
		t.Error("a finished timer must leave the list")
	}
	// a second timer running out joins the ring instead of starting another
	ts.apply(timerFinished, timer{id: "b", name: "egg"})
	if !ts.stopRinging() {
		t.Fatal("stopRinging = false while ringing")
	}
	if ts.stopRinging() {
		t.Error("stopRinging = true although nothing rings")
	}
	select {
	case <-sink.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the sound output stayed open after the stop")
	}
	waitFor(t, "the music to come back", func() bool {
		l, ok := levels.last()
		return ok && l == 1
	})
}

func TestAlarmEndsByItself(t *testing.T) {
	ts, _, sink, _ := newTestTimers(t)
	ts.apply(timerFinished, timer{id: "a", name: "tea"})
	ts.mu.Lock()
	ts.ringing.cancel() // as the timeout would
	ts.mu.Unlock()
	select {
	case <-sink.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the sound output stayed open after the timeout")
	}
	waitFor(t, "the ring to end", func() bool {
		ts.mu.Lock()
		defer ts.mu.Unlock()
		return ts.ringing == nil
	})
}

func TestAlarmPCMStartsLoudAndEndsWithAPause(t *testing.T) {
	pcm := alarmPCM(ringRate)
	if len(pcm)%4 != 0 {
		t.Fatalf("length %d is not a whole number of stereo frames", len(pcm))
	}
	if bytes.Equal(pcm[2000:6000], make([]byte, 4000)) {
		t.Error("the alarm starts silent")
	}
	if !bytes.Equal(pcm[len(pcm)-4000:], make([]byte, 4000)) {
		t.Error("the alarm must end with a pause")
	}
}

func TestTimerEventReachesTheSatellite(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	ha := connectHA(t, sat)
	ha.send(msgTimerEvent, timerEventPayload(timerStarted, "a", "tea", 60, 60, true))
	waitFor(t, "the timer", func() bool {
		sat.timers.mu.Lock()
		defer sat.timers.mu.Unlock()
		return len(sat.timers.timers) == 1
	})
}

func TestActionButtonStopsTheAlarmBeforeAnythingElse(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	sat.timers.apply(timerFinished, timer{id: "a", name: "tea"})
	sat.actionButton(eventPress)
	if sat.timers.stopRinging() {
		t.Error("the alarm still rings after the button press")
	}
}

func TestWakeUpStopsTheAlarm(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	ha := connectHA(t, sat)
	sat.timers.apply(timerFinished, timer{id: "a", name: "tea"})
	done := startVoice(t, sat, ha, io.NopCloser(bytes.NewReader(nil)))
	acceptStart(t, ha, "jarvis")
	if sat.timers.stopRinging() {
		t.Error("the alarm still rings after a voice session started")
	}
	sat.stopVoice()
	<-done
}
