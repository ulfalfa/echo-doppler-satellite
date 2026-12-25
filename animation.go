package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const minStep = 10 * time.Millisecond // keeps a loop of tiny steps from spinning

type animStep struct {
	dur   time.Duration
	frame ringFrame
}

// animation is a pattern of the Echo: steps before the "loop" line play
// once, the steps after it repeat. Without a "loop" line the pattern plays
// once and its last picture stays.
type animation struct {
	once []animStep
	loop []animStep
}

// parseAnimation reads the pattern file format: "loop", or "ms:" followed by
// twelve colors as RGB hex of 3 or 6 digits, comma separated. Comments start
// with #, and "interruptible" (a pattern may be replaced at any time, which
// every pattern may here) is accepted. A line with more than twelve colors
// uses the first twelve, as the Echo's daemon does with its nightday pattern.
func parseAnimation(r io.Reader) (animation, error) {
	var a animation
	looping := false
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "", strings.HasPrefix(line, "#"), line == "interruptible":
		case line == "loop":
			looping = true
		default:
			step, err := parseStep(line)
			if err != nil {
				return animation{}, fmt.Errorf("line %d: %w", n, err)
			}
			if looping {
				a.loop = append(a.loop, step)
			} else {
				a.once = append(a.once, step)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return animation{}, fmt.Errorf("read pattern: %w", err)
	}
	if len(a.once)+len(a.loop) == 0 {
		return animation{}, fmt.Errorf("pattern has no pictures")
	}
	return a, nil
}

func parseStep(line string) (animStep, error) {
	ms, colors, ok := strings.Cut(line, ":")
	if !ok {
		return animStep{}, fmt.Errorf("expected \"ms:colors\" or \"loop\", got %q", line)
	}
	dur, err := strconv.Atoi(strings.TrimSpace(ms))
	if err != nil || dur < 0 {
		return animStep{}, fmt.Errorf("bad duration %q", ms)
	}
	parts := strings.Split(strings.TrimSuffix(strings.TrimSpace(colors), ","), ",")
	if len(parts) < ringSegments {
		return animStep{}, fmt.Errorf("%d colors, want %d", len(parts), ringSegments)
	}
	step := animStep{dur: max(time.Duration(dur)*time.Millisecond, minStep)}
	for i, p := range parts[:ringSegments] {
		c, err := parseColor(strings.TrimSpace(p))
		if err != nil {
			return animStep{}, err
		}
		step.frame[i] = c
	}
	return step, nil
}

func parseColor(s string) (Color, error) {
	v, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return Color{}, fmt.Errorf("bad color %q", s)
	}
	switch len(s) {
	case 3:
		return Color{byte(v>>8&0xF) * 17, byte(v>>4&0xF) * 17, byte(v&0xF) * 17}, nil
	case 6:
		return Color{byte(v >> 16), byte(v >> 8), byte(v)}, nil
	}
	return Color{}, fmt.Errorf("bad color %q: want 3 or 6 hex digits", s)
}

// play shows the pattern until ctx ends, dimmed by scale.
func (a animation) play(ctx context.Context, scale float64, show func(ringFrame)) {
	for _, st := range a.once {
		if !holdStep(ctx, st, scale, show) {
			return
		}
	}
	if len(a.loop) == 0 {
		<-ctx.Done() // the last picture stays
		return
	}
	for {
		for _, st := range a.loop {
			if !holdStep(ctx, st, scale, show) {
				return
			}
		}
	}
}

func holdStep(ctx context.Context, st animStep, scale float64, show func(ringFrame)) bool {
	show(scaleFrame(st.frame, scale))
	t := time.NewTimer(st.dur)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// patternSource provides the patterns by name.
type patternSource interface {
	// Names lists the patterns that are meant to be shown; names starting
	// with an underscore are internal to the Echo and left out.
	Names() ([]string, error)
	Load(name string) (animation, error)
}

// dirPatterns reads NAME.animation files from a directory and keeps the
// ones it has parsed.
type dirPatterns struct {
	dir string

	mu    sync.Mutex
	cache map[string]animation
}

func newDirPatterns(dir string) *dirPatterns {
	return &dirPatterns{dir: dir, cache: map[string]animation{}}
}

func (p *dirPatterns) Names() ([]string, error) {
	entries, err := os.ReadDir(p.dir)
	if err != nil {
		return nil, fmt.Errorf("list patterns in %s: %w", p.dir, err)
	}
	var names []string
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".animation")
		if ok && !strings.HasPrefix(name, "_") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names, nil
}

func (p *dirPatterns) Load(name string) (animation, error) {
	if name == "" || strings.ContainsAny(name, "/\\") || strings.HasPrefix(name, ".") {
		return animation{}, fmt.Errorf("invalid pattern name %q", name)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if a, ok := p.cache[name]; ok {
		return a, nil
	}
	path := filepath.Join(p.dir, name+".animation")
	f, err := os.Open(path)
	if err != nil {
		return animation{}, fmt.Errorf("open pattern %s: %w", name, err)
	}
	defer f.Close()
	a, err := parseAnimation(f)
	if err != nil {
		return animation{}, fmt.Errorf("pattern %s: %w", name, err)
	}
	p.cache[name] = a
	return a, nil
}
