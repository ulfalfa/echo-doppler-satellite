package main

import (
	"context"
	"log"
	"sort"
	"sync"
	"time"
)

// ringPriority orders the things that want the ring: the higher one is
// shown, and when it lets go the one below comes back.
type ringPriority int

const (
	ringBase    ringPriority = iota // the light entity: what the ring shows when nothing happens
	ringTimer                       // the countdown of a timer, and its alarm
	ringSession                     // a voice session: listening, thinking, speaking
	ringNotice                      // a short answer to something the user just did, such as the volume
)

// ringContent is what a claim wants shown. The zero value shows nothing.
type ringContent struct {
	pattern  string // name of a pattern, or
	solid    Color  // one color on all LEDs when hasSolid, or
	hasSolid bool
	frame    ringFrame // a still picture when hasFrame
	hasFrame bool
	scale    float64 // brightness 0..1 for a pattern
}

func frameContent(f ringFrame) ringContent { return ringContent{frame: f, hasFrame: true} }

func patternContent(name string, scale float64) ringContent {
	return ringContent{pattern: name, scale: scale}
}

func solidContent(c Color) ringContent { return ringContent{solid: c, hasSolid: true} }

func (c ringContent) empty() bool { return c.pattern == "" && !c.hasSolid && !c.hasFrame }

// ringDriver owns the ring: one goroutine writes to it, everything else
// takes a claim and says what it wants.
type ringDriver struct {
	hw       ringWriter
	patterns patternSource
	log      *log.Logger
	// observe, if set, is told about every change of a claim.
	observe func(ringPriority, ringContent)

	mu      sync.Mutex
	claims  []*ringClaim
	seq     uint64
	changed chan struct{}
	lastErr string
}

func newRingDriver(hw ringWriter, patterns patternSource, logger *log.Logger) *ringDriver {
	return &ringDriver{hw: hw, patterns: patterns, log: logger, changed: make(chan struct{}, 1)}
}

// ringClaim is one holder's hold on the ring.
type ringClaim struct {
	d        *ringDriver
	priority ringPriority
	seq      uint64

	mu      sync.Mutex
	content ringContent
	rev     uint64
	expires time.Time // zero: the content stays until it is replaced
}

// Claim takes a place in the stack. Nothing is shown until it has content.
func (d *ringDriver) Claim(p ringPriority) *ringClaim {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.seq++
	c := &ringClaim{d: d, priority: p, seq: d.seq}
	d.claims = append(d.claims, c)
	return c
}

// Show puts content on the ring and leaves it there.
func (c *ringClaim) Show(content ringContent) { c.show(content, time.Time{}) }

// ShowFor puts content on the ring for a while; then whatever is below comes back.
func (c *ringClaim) ShowFor(content ringContent, d time.Duration) { c.show(content, time.Now().Add(d)) }

func (c *ringClaim) show(content ringContent, expires time.Time) {
	c.mu.Lock()
	c.content = content
	c.expires = expires
	c.rev++
	c.mu.Unlock()
	if c.d.observe != nil {
		c.d.observe(c.priority, content)
	}
	c.d.wake()
}

// Clear gives the ring up; what is below comes back.
func (c *ringClaim) Clear() { c.Show(ringContent{}) }

func (c *ringClaim) get() (ringContent, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.expires.IsZero() && !time.Now().Before(c.expires) {
		return ringContent{}, c.rev // run out: nothing to show any more
	}
	return c.content, c.rev
}

func (c *ringClaim) deadline() (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.expires, !c.expires.IsZero()
}

func (d *ringDriver) wake() {
	select {
	case d.changed <- struct{}{}:
	default:
	}
}

// top is the claim that is shown: the highest priority, and among equals the
// one taken last, out of those with content.
func (d *ringDriver) top() (*ringClaim, uint64) {
	d.mu.Lock()
	live := make([]*ringClaim, 0, len(d.claims))
	for _, c := range d.claims {
		if content, _ := c.get(); !content.empty() {
			live = append(live, c)
		}
	}
	d.mu.Unlock()
	if len(live) == 0 {
		return nil, 0
	}
	sort.SliceStable(live, func(i, j int) bool {
		if live[i].priority != live[j].priority {
			return live[i].priority > live[j].priority
		}
		return live[i].seq > live[j].seq
	})
	_, rev := live[0].get()
	return live[0], rev
}

// Run drives the ring until ctx ends.
func (d *ringDriver) Run(ctx context.Context) {
	for ctx.Err() == nil {
		top, rev := d.top()
		d.render(ctx, top, rev)
	}
}

// render shows one claim until something about it changes.
func (d *ringDriver) render(ctx context.Context, top *ringClaim, rev uint64) {
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if top != nil {
		if until, ok := top.deadline(); ok {
			var stop context.CancelFunc
			rctx, stop = context.WithDeadline(rctx, until)
			defer stop()
		}
	}
	// A change that does not concern what is shown, such as a claim below
	// being repainted, must not restart the animation on top.
	go func() {
		for {
			select {
			case <-d.changed:
				if now, nowRev := d.top(); now != top || nowRev != rev {
					cancel()
					return
				}
			case <-rctx.Done():
				return
			}
		}
	}()

	if top == nil {
		d.show(ringFrame{})
		<-rctx.Done()
		return
	}
	content, _ := top.get()
	switch {
	case content.hasFrame:
		d.show(content.frame)
		<-rctx.Done()
	case content.hasSolid:
		var f ringFrame
		for i := range f {
			f[i] = content.solid
		}
		d.show(f)
		<-rctx.Done()
	default:
		a, err := d.patterns.Load(content.pattern)
		if err != nil {
			d.log.Printf("ring: %v", err)
			d.show(ringFrame{})
			<-rctx.Done()
			return
		}
		a.play(rctx, content.scale, d.show)
	}
}

// show writes a frame. A failing write is reported once per kind of error:
// an animation would repeat it at every step.
func (d *ringDriver) show(f ringFrame) {
	err := d.hw.WriteFrame(f)
	if err == nil {
		d.lastErr = ""
		return
	}
	if msg := err.Error(); msg != d.lastErr {
		d.log.Printf("ring: %v", err)
		d.lastErr = msg
	}
}

// Takeover prepares the hardware for the driver, if it needs it. It is called
// once the Echo's own LED daemon is gone and before Run.
func (d *ringDriver) Takeover() error {
	if t, ok := d.hw.(interface{ Takeover() error }); ok {
		return t.Takeover()
	}
	return nil
}

func (d *ringDriver) Patterns() ([]string, error) { return d.patterns.Names() }
