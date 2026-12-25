package main

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

func fill(c Color) ringFrame {
	var f ringFrame
	for i := range f {
		f[i] = c
	}
	return f
}

// rainbowFirstFrame is the first picture of the Echo's rainbow pattern
// (F00,F70,FF0,7F0,0F0,0F7,0FF,07F,00F,70F,F0F,F07).
func rainbowFirstFrame(t *testing.T) ringFrame {
	t.Helper()
	a, err := parseAnimation(strings.NewReader("loop\n66:F00,F70,FF0,7F0,0F0,0F7,0FF,07F,00F,70F,F0F,F07\n"))
	if err != nil {
		t.Fatal(err)
	}
	return a.loop[0].frame
}

func TestChipValuesMatchWhatTheEchoDaemonWrote(t *testing.T) {
	// measured on the device while its daemon showed this picture
	want := [ringChips][channelsPerChip]byte{
		{119, 255, 255, 255, 255, 119, 0, 0, 0},
		{119, 0, 0, 0, 0, 119, 255, 255, 255},
		{0, 255, 0, 255, 0, 255, 119, 255, 0},
		{255, 0, 255, 0, 255, 0, 0, 119, 255},
	}
	if got := chipValues(rainbowFirstFrame(t)); got != want {
		t.Errorf("chip values = %v, want %v", got, want)
	}
}

func TestSolidColorsUseTheChannelLayout(t *testing.T) {
	if got := chipValues(fill(Color{255, 0, 0}))[0]; got != [channelsPerChip]byte{0, 0, 0, 0, 0, 0, 255, 255, 255} {
		t.Errorf("red = %v, want red on channels 6-8", got)
	}
	if got := chipValues(fill(Color{0, 0, 255}))[3]; got != [channelsPerChip]byte{0, 255, 0, 255, 0, 255, 0, 0, 0} {
		t.Errorf("blue = %v, want blue on channels 1, 3 and 5", got)
	}
}

func TestEveryPositionIsWiredOnce(t *testing.T) {
	seen := map[[2]int]bool{}
	for _, p := range ringPositions {
		key := [2]int{p.chip, p.led}
		if seen[key] {
			t.Errorf("chip %d led %d is used twice", p.chip, p.led)
		}
		seen[key] = true
	}
	if len(seen) != ringSegments {
		t.Errorf("%d positions wired, want %d", len(seen), ringSegments)
	}
}

func TestLP5523RingWritesChangedChipsOnly(t *testing.T) {
	dir := t.TempDir()
	var files []string
	for i := 0; i < ringChips; i++ {
		p := filepath.Join(dir, "all_leds"+string(rune('0'+i)))
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		files = append(files, p)
	}
	ring, err := newLP5523Ring(files)
	if err != nil {
		t.Fatal(err)
	}
	if err := ring.WriteFrame(rainbowFirstFrame(t)); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(files[0])
	if string(got) != "119 255 255 255 255 119 0 0 0\n" {
		t.Errorf("chip 0 file = %q", got)
	}
	// a changed file stays untouched when the frame is the same
	if err := os.WriteFile(files[0], []byte("marker"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ring.WriteFrame(rainbowFirstFrame(t)); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(files[0]); string(got) != "marker" {
		t.Errorf("an unchanged chip was written again: %q", got)
	}
}

func TestLP5523RingNeedsFourChips(t *testing.T) {
	if _, err := newLP5523Ring([]string{"a", "b"}); err == nil {
		t.Error("two files must be an error")
	}
}

func TestParseColor(t *testing.T) {
	for in, want := range map[string]Color{
		"F30": {255, 51, 0}, "000": {}, "FF8000": {255, 128, 0}, "0a0B0c": {10, 11, 12},
	} {
		got, err := parseColor(in)
		if err != nil || got != want {
			t.Errorf("parseColor(%q) = %v, %v, want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "FF", "FFFF", "GGG", "1234567"} {
		if _, err := parseColor(bad); err == nil {
			t.Errorf("parseColor(%q) must fail", bad)
		}
	}
}

const twelve = "F00,F00,F00,F00,F00,F00,F00,F00,F00,F00,F00,F00"

func TestParseAnimationLoopSemantics(t *testing.T) {
	a, err := parseAnimation(strings.NewReader("50:" + twelve + ",\n\n100:" + twelve + "\nloop\n200:" + twelve + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(a.once) != 2 || len(a.loop) != 1 {
		t.Fatalf("once = %d, loop = %d, want 2 and 1", len(a.once), len(a.loop))
	}
	if a.once[0].dur != 50*time.Millisecond || a.loop[0].dur != 200*time.Millisecond {
		t.Errorf("durations = %v, %v", a.once[0].dur, a.loop[0].dur)
	}
	if a.once[0].frame[3] != (Color{255, 0, 0}) {
		t.Errorf("frame = %v", a.once[0].frame)
	}
}

func TestParseAnimationAcceptsTheDevicesVariants(t *testing.T) {
	text := "# READY\ninterruptible\nloop\n50:" + twelve + ",F00\n" // comment, keyword, 13 colors
	a, err := parseAnimation(strings.NewReader(text))
	if err != nil || len(a.loop) != 1 {
		t.Fatalf("loop = %d steps, err = %v", len(a.loop), err)
	}
}

func TestParseAnimationRejectsBrokenFiles(t *testing.T) {
	for name, text := range map[string]string{
		"empty":        "",
		"only loop":    "loop\n",
		"few colors":   "50:F00,F00\n",
		"bad duration": "x:" + twelve + "\n",
		"no colon":     "hello\n",
		"bad color":    "50:ZZZ,F00,F00,F00,F00,F00,F00,F00,F00,F00,F00,F00\n",
	} {
		if _, err := parseAnimation(strings.NewReader(text)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestShortStepsAreRaisedToTheMinimum(t *testing.T) {
	a, err := parseAnimation(strings.NewReader("loop\n0:" + twelve + "\n"))
	if err != nil || a.loop[0].dur != minStep {
		t.Errorf("step = %v, err = %v, want %v", a.loop[0].dur, err, minStep)
	}
}

// recorder is a ringWriter that remembers what it was given.
type recorder struct {
	mu     sync.Mutex
	frames []ringFrame
}

func (r *recorder) WriteFrame(f ringFrame) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.frames = append(r.frames, f)
	return nil
}

func (r *recorder) snapshot() []ringFrame {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]ringFrame(nil), r.frames...)
}

func (r *recorder) last() (ringFrame, bool) {
	s := r.snapshot()
	if len(s) == 0 {
		return ringFrame{}, false
	}
	return s[len(s)-1], true
}

func TestPlayRunsTheIntroOnceThenLoops(t *testing.T) {
	red, green, blue := fill(Color{255, 0, 0}), fill(Color{0, 255, 0}), fill(Color{0, 0, 255})
	a := animation{
		once: []animStep{{minStep, red}},
		loop: []animStep{{minStep, green}, {minStep, blue}},
	}
	rec := &recorder{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.play(ctx, 1, func(f ringFrame) { rec.WriteFrame(f) }); close(done) }()
	waitFor(t, "the loop to run twice", func() bool { return len(rec.snapshot()) >= 6 })
	cancel()
	<-done
	got := rec.snapshot()[:6]
	want := []ringFrame{red, green, blue, green, blue, green}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("frames = %v, want intro once then green/blue", got)
	}
}

func TestPlayWithoutLoopHoldsTheLastPicture(t *testing.T) {
	red, blue := fill(Color{255, 0, 0}), fill(Color{0, 0, 255})
	a := animation{once: []animStep{{minStep, red}, {minStep, blue}}}
	rec := &recorder{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.play(ctx, 1, func(f ringFrame) { rec.WriteFrame(f) })
	time.Sleep(10 * minStep)
	if got := rec.snapshot(); !reflect.DeepEqual(got, []ringFrame{red, blue}) {
		t.Errorf("frames = %v, want red then blue once", got)
	}
}

func TestPlayDimsTheFrames(t *testing.T) {
	a := animation{loop: []animStep{{minStep, fill(Color{200, 100, 0})}}}
	rec := &recorder{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.play(ctx, 0.5, func(f ringFrame) { rec.WriteFrame(f) })
	waitFor(t, "a frame", func() bool { _, ok := rec.last(); return ok })
	if got, _ := rec.last(); got[0] != (Color{100, 50, 0}) {
		t.Errorf("dimmed color = %v, want {100 50 0}", got[0])
	}
}

type mapPatterns map[string]animation

func (m mapPatterns) Names() ([]string, error) {
	var names []string
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	return names, nil
}

func (m mapPatterns) Load(name string) (animation, error) {
	a, ok := m[name]
	if !ok {
		return animation{}, os.ErrNotExist
	}
	return a, nil
}

func newTestDriver(patterns mapPatterns) (*ringDriver, *recorder) {
	rec := &recorder{}
	return newRingDriver(rec, patterns, log.New(io.Discard, "", 0)), rec
}

func runDriver(t *testing.T, d *ringDriver) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

func waitLast(t *testing.T, rec *recorder, want ringFrame) {
	t.Helper()
	waitFor(t, "the ring to show the frame", func() bool { got, ok := rec.last(); return ok && got == want })
}

func TestHigherClaimWinsAndLowerComesBack(t *testing.T) {
	green := fill(Color{0, 255, 0})
	d, rec := newTestDriver(mapPatterns{"green": {loop: []animStep{{100 * time.Millisecond, green}}}})
	runDriver(t, d)
	base, session := d.Claim(ringBase), d.Claim(ringSession)

	base.Show(solidContent(Color{0, 0, 255}))
	waitLast(t, rec, fill(Color{0, 0, 255}))
	session.Show(patternContent("green", 1))
	waitLast(t, rec, green)
	session.Clear()
	waitLast(t, rec, fill(Color{0, 0, 255}))
	base.Clear()
	waitLast(t, rec, ringFrame{})
}

func TestChangeBelowDoesNotRestartThePatternOnTop(t *testing.T) {
	a, b := fill(Color{255, 0, 0}), fill(Color{0, 255, 0})
	d, rec := newTestDriver(mapPatterns{"intro": {once: []animStep{{minStep, a}, {minStep, b}}}})
	runDriver(t, d)
	base, session := d.Claim(ringBase), d.Claim(ringSession)
	session.Show(patternContent("intro", 1))
	waitLast(t, rec, b)
	n := len(rec.snapshot())
	base.Show(solidContent(Color{0, 0, 255})) // does not concern what is on top
	time.Sleep(5 * minStep)
	if got := len(rec.snapshot()); got != n {
		t.Errorf("the pattern on top was redrawn: %d frames after the change, %d before", got, n)
	}
}

func TestUnknownPatternShowsDark(t *testing.T) {
	d, rec := newTestDriver(mapPatterns{})
	runDriver(t, d)
	d.Claim(ringSession).Show(patternContent("missing", 1))
	waitLast(t, rec, ringFrame{})
}

func TestPatternFilesOfTheDevice(t *testing.T) {
	dir := os.Getenv("ECHOSAT_LEDD_DIR")
	if dir == "" {
		t.Skip("set ECHOSAT_LEDD_DIR to a copy of /usr/local/etc/ledd to check every pattern file")
	}
	p := newDirPatterns(dir)
	names, err := p.Names()
	if err != nil || len(names) == 0 {
		t.Fatalf("names = %v, err = %v", names, err)
	}
	for _, n := range names {
		if _, err := p.Load(n); err != nil {
			t.Errorf("%v", err)
		}
	}
	t.Logf("%d patterns parsed", len(names))
}

func TestDirPatterns(t *testing.T) {
	dir := t.TempDir()
	for name, text := range map[string]string{
		"solid_red.animation": "loop\n1000:" + twelve + "\n",
		"_internal.animation": "loop\n1000:" + twelve + "\n",
		"notes.txt":           "ignore me",
		"broken.animation":    "loop\nnonsense\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	p := newDirPatterns(dir)
	names, err := p.Names()
	if err != nil || !reflect.DeepEqual(names, []string{"broken", "solid_red"}) {
		t.Errorf("names = %v, err = %v, want broken and solid_red only", names, err)
	}
	if _, err := p.Load("solid_red"); err != nil {
		t.Errorf("load: %v", err)
	}
	if _, err := p.Load("broken"); err == nil {
		t.Error("a broken pattern must be an error")
	}
	for _, bad := range []string{"", "../x", "a/b", ".hidden"} {
		if _, err := p.Load(bad); err == nil {
			t.Errorf("Load(%q) must fail", bad)
		}
	}
}

func TestTakeoverSwitchesTheEnginesOffAndBlanksTheChips(t *testing.T) {
	dir := t.TempDir()
	var files []string
	for i := 0; i < ringChips; i++ {
		chip := filepath.Join(dir, "chip"+string(rune('0'+i)))
		if err := os.MkdirAll(chip, 0o755); err != nil {
			t.Fatal(err)
		}
		for e := 1; e <= enginesPerChip; e++ {
			if err := os.WriteFile(filepath.Join(chip, "engine"+string(rune('0'+e))+"_mode"), []byte("run\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		all := filepath.Join(chip, "all_leds")
		if err := os.WriteFile(all, []byte("9 9 9 9 9 9 9 9 9\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		files = append(files, all)
	}
	ring, err := newLP5523Ring(files)
	if err != nil {
		t.Fatal(err)
	}
	if err := ring.WriteFrame(fill(Color{})); err != nil { // the cache now believes the chips are black
		t.Fatal(err)
	}
	if err := ring.Takeover(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < ringChips; i++ {
		chip := filepath.Dir(files[i])
		for e := 1; e <= enginesPerChip; e++ {
			if got, _ := os.ReadFile(filepath.Join(chip, "engine"+string(rune('0'+e))+"_mode")); string(got) != "disabled\n" {
				t.Errorf("chip %d engine %d = %q, want disabled", i, e, got)
			}
		}
		if got, _ := os.ReadFile(files[i]); string(got) != "0 0 0 0 0 0 0 0 0\n" {
			t.Errorf("chip %d is not blank: %q", i, got)
		}
	}
	// the first frame after the takeover must be written even if it is black
	if err := os.WriteFile(files[0], []byte("marker"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ring.WriteFrame(fill(Color{})); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(files[0]); string(got) != "marker" {
		t.Errorf("black after black was written again: %q", got)
	}
}

func TestDriverTakeoverWithoutHardwareSupportIsFine(t *testing.T) {
	d, _ := newTestDriver(mapPatterns{})
	if err := d.Takeover(); err != nil {
		t.Errorf("takeover: %v", err)
	}
}

func TestATimedClaimRunsOutAndWhatIsBelowComesBack(t *testing.T) {
	d, rec := newTestDriver(mapPatterns{})
	runDriver(t, d)
	base, notice := d.Claim(ringBase), d.Claim(ringNotice)
	base.Show(solidContent(Color{0, 0, 255}))
	waitLast(t, rec, fill(Color{0, 0, 255}))
	notice.ShowFor(frameContent(fill(Color{255, 0, 0})), 80*time.Millisecond)
	waitLast(t, rec, fill(Color{255, 0, 0}))
	waitLast(t, rec, fill(Color{0, 0, 255}))
}

func TestANoticeSitsAboveASessionPattern(t *testing.T) {
	d, _ := newTestDriver(mapPatterns{"p": {loop: []animStep{{minStep, fill(Color{0, 255, 0})}}}})
	session, notice := d.Claim(ringSession), d.Claim(ringNotice)
	session.Show(patternContent("p", 1))
	notice.ShowFor(frameContent(fill(Color{255, 0, 0})), time.Minute)
	if top, _ := d.top(); top != notice {
		t.Error("a notice must be shown over a session pattern")
	}
}
