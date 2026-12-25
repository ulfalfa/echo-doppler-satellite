package main

import (
	"context"
	"fmt"
	"log"
	"math"
	"sync"
	"time"
)

// Timer events (VoiceAssistantTimerEventResponse in api.proto) that Home
// Assistant sends when a timer of the device changes. Home Assistant keeps
// the timers; the device only shows the countdown and rings.
const (
	timerStarted   = 0
	timerUpdated   = 1
	timerCancelled = 2
	timerFinished  = 3

	msgTimerEvent = 115
)

const (
	timerTick    = time.Second
	ringPulse    = 500 * time.Millisecond
	ringTimeout  = 5 * time.Minute // a ring nobody stopped ends by itself
	staleAfter   = 10 * time.Second
	duckRinging  = 0.25
	pausedBright = 0.25
	ringRate     = 48000 // the sample rate of the Echo's sink
)

var (
	countdownColor = Color{255, 140, 0}
	ringColor      = Color{255, 40, 0}
)

// timer is one countdown as Home Assistant last described it.
type timer struct {
	id     string
	name   string
	total  time.Duration
	left   time.Duration // what was left at the moment at
	at     time.Time
	active bool // false while paused
}

func (t timer) remaining(now time.Time) time.Duration {
	if !t.active {
		return t.left
	}
	return max(0, t.left-now.Sub(t.at))
}

// timerSet shows the timers on the ring and rings when one has run out.
type timerSet struct {
	claim *ringClaim
	log   *log.Logger
	now   func() time.Time

	// openSink and duck are set by the program that has sound; without them
	// the ring is silent.
	openSink sinkOpener
	duck     func(level float64)

	wake chan struct{}

	mu      sync.Mutex
	timers  map[string]*timer
	ringing *ringing // nil unless a timer is ringing
	shown   bool     // the countdown is on the ring
	last    ringFrame
}

// ringing is a ring that is going on.
type ringing struct{ cancel context.CancelFunc }

func newTimerSet(claim *ringClaim, logger *log.Logger, now func() time.Time) *timerSet {
	return &timerSet{claim: claim, log: logger, now: now, wake: make(chan struct{}, 1), timers: map[string]*timer{}}
}

func (t *timerSet) notify() {
	select {
	case t.wake <- struct{}{}:
	default:
	}
}

// handle applies a timer event from Home Assistant.
func (t *timerSet) handle(payload []byte) error {
	m, err := parseMessage(payload)
	if err != nil {
		return fmt.Errorf("parse timer event: %w", err)
	}
	t.apply(uint32(m.uvarint(1)), timer{
		id:     m.str(2),
		name:   m.str(3),
		total:  time.Duration(m.uvarint(4)) * time.Second,
		left:   time.Duration(m.uvarint(5)) * time.Second,
		active: m.boolean(6),
	})
	return nil
}

func (t *timerSet) apply(typ uint32, tm timer) {
	tm.at = t.now()
	t.mu.Lock()
	switch typ {
	case timerStarted, timerUpdated:
		t.timers[tm.id] = &tm
	case timerCancelled:
		delete(t.timers, tm.id)
	case timerFinished:
		delete(t.timers, tm.id)
		t.startRinging(tm.name)
	default:
		t.log.Printf("timers: ignoring event type %d", typ)
	}
	t.mu.Unlock()
	t.notify()
}

// run redraws the countdown until ctx ends.
func (t *timerSet) run(ctx context.Context) {
	tick := time.NewTicker(timerTick)
	defer tick.Stop()
	for {
		t.render()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-t.wake:
		}
	}
}

func (t *timerSet) render() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ringing != nil {
		return
	}
	now := t.now()
	for id, tm := range t.timers {
		if tm.active && tm.remaining(now) == 0 && now.Sub(tm.at) > tm.left+staleAfter {
			t.log.Printf("timers: no finish event for %q, dropping it", tm.name)
			delete(t.timers, id)
		}
	}
	f, ok := countdown(t.timers, now)
	switch {
	case !ok && t.shown:
		t.claim.Clear()
		t.shown = false
	case ok && (!t.shown || f != t.last):
		t.claim.Show(frameContent(f))
		t.shown, t.last = true, f
	}
}

// countdown is the picture of the timer that ends first: a ring that empties
// clockwise. A paused timer is shown dim; running ones come first.
func countdown(timers map[string]*timer, now time.Time) (ringFrame, bool) {
	var best *timer
	for _, tm := range timers {
		switch {
		case best == nil:
			best = tm
		case tm.active != best.active:
			if tm.active {
				best = tm
			}
		case tm.remaining(now) < best.remaining(now):
			best = tm
		}
	}
	var f ringFrame
	if best == nil {
		return f, false
	}
	level := 0.0
	if best.total > 0 {
		level = ringSegments * float64(best.remaining(now)) / float64(best.total)
	}
	if best.remaining(now) > 0 {
		level = max(level, 0.2) // a timer that is not over keeps one dim LED
	}
	bright := 1.0
	if !best.active {
		bright = pausedBright
	}
	for i := range f {
		on := min(1, max(0, level-float64(i))) * bright
		f[i] = Color{scaleByte(countdownColor.R, on), scaleByte(countdownColor.G, on), scaleByte(countdownColor.B, on)}
	}
	return f, true
}

// startRinging starts the ring unless one is going on already: one ring
// covers however many timers have run out. t.mu is held.
func (t *timerSet) startRinging(name string) {
	if t.ringing != nil {
		return
	}
	t.log.Printf("timers: %q has run out", name)
	ctx, cancel := context.WithTimeout(context.Background(), ringTimeout)
	r := &ringing{cancel: cancel}
	t.ringing = r
	go t.ring(ctx, r)
}

// stopRinging silences the ring, if there is one, and reports whether it did.
func (t *timerSet) stopRinging() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ringing == nil {
		return false
	}
	t.log.Printf("timers: ring stopped")
	t.ringing.cancel()
	t.ringing = nil
	t.shown = false
	t.notify()
	return true
}

// ring flashes the ring and plays the alarm until ctx ends.
func (t *timerSet) ring(ctx context.Context, r *ringing) {
	if t.duck != nil {
		t.duck(duckRinging)
		defer t.duck(1)
	}
	if t.openSink != nil {
		go t.playAlarm(ctx)
	}
	tick := time.NewTicker(ringPulse)
	defer tick.Stop()
	on := true
	for {
		t.mu.Lock()
		if t.ringing != r {
			t.mu.Unlock()
			return
		}
		if on {
			t.claim.Show(solidContent(ringColor))
		} else {
			t.claim.Show(frameContent(ringFrame{}))
		}
		t.mu.Unlock()
		on = !on
		select {
		case <-ctx.Done():
			t.mu.Lock()
			if t.ringing == r { // the time ran out: nobody stopped it
				t.ringing = nil
				t.shown = false
			}
			t.mu.Unlock()
			t.notify()
			return
		case <-tick.C:
		}
	}
}

func (t *timerSet) playAlarm(ctx context.Context) {
	sink, err := t.openSink(pcmFormat{rate: ringRate, channels: 2, bits: 16})
	if err != nil {
		t.log.Printf("timers: open the sound output: %v", err)
		return
	}
	go func() { <-ctx.Done(); sink.Close() }()
	defer sink.Close()
	pcm := alarmPCM(ringRate)
	for ctx.Err() == nil {
		if _, err := sink.Write(pcm); err != nil {
			if ctx.Err() == nil {
				t.log.Printf("timers: play the alarm: %v", err)
			}
			return
		}
	}
}

// alarmPCM is one round of the alarm: four short beeps and a pause, as
// stereo 16-bit samples.
func alarmPCM(rate int) []byte {
	const (
		freq    = 1175.0 // D6
		beepMS  = 130
		gapMS   = 90
		pauseMS = 1000
		beeps   = 4
		peak    = 0.45
		fadeMS  = 8
	)
	ms := func(n int) int { return rate * n / 1000 }
	total := beeps*(ms(beepMS)+ms(gapMS)) + ms(pauseMS)
	out := make([]byte, 0, total*4)
	put := func(v float64) {
		s := int16(v * math.MaxInt16)
		for range 2 { // both channels
			out = append(out, byte(s), byte(uint16(s)>>8))
		}
	}
	for range beeps {
		n := ms(beepMS)
		fade := ms(fadeMS)
		for i := range n {
			env := 1.0
			if i < fade {
				env = float64(i) / float64(fade)
			} else if n-i < fade {
				env = float64(n-i) / float64(fade)
			}
			put(peak * env * math.Sin(2*math.Pi*freq*float64(i)/float64(rate)))
		}
		for range ms(gapMS) {
			put(0)
		}
	}
	for range ms(pauseMS) {
		put(0)
	}
	return out
}
