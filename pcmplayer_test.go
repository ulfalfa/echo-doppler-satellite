package main

import (
	"bytes"
	"context"
	"io"
	"log"
	"sync"
	"testing"
	"time"
)

var (
	stereo48 = pcmFormat{rate: 48000, channels: 2, bits: 16}
	stereo44 = pcmFormat{rate: 44100, channels: 2, bits: 16}
)

// memSink collects what is written to it.
type memSink struct {
	mu     sync.Mutex
	data   []byte
	closed bool
	format pcmFormat
	opened int64 // our clock when the output was opened
}

func (m *memSink) Write(b []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return 0, io.ErrClosedPipe
	}
	m.data = append(m.data, b...)
	return len(b), nil
}

func (m *memSink) Close() error {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	return nil
}

func (m *memSink) written() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]byte(nil), m.data...)
}

func (m *memSink) isClosed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

type testOutput struct {
	mu    sync.Mutex
	sinks []*memSink
}

// open is a sinkOpener that writes to memory.
func (o *testOutput) open(f pcmFormat) (pcmSink, error) {
	s := &memSink{format: f}
	o.mu.Lock()
	o.sinks = append(o.sinks, s)
	o.mu.Unlock()
	return s, nil
}

func (o *testOutput) all() []*memSink {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]*memSink(nil), o.sinks...)
}

func (o *testOutput) last() *memSink {
	s := o.all()
	if len(s) == 0 {
		return nil
	}
	return s[len(s)-1]
}

const testLeadUS = 20_000

// newTestPCMPlayer runs a player whose clock is ours and whose server time is
// the same as our time, writing to memory.
func newTestPCMPlayer(t *testing.T) (*pcmPlayer, *testOutput, func() int64) {
	t.Helper()
	begin := time.Now()
	now := func() int64 { return time.Since(begin).Microseconds() }
	out := &testOutput{}
	open := func(f pcmFormat) (pcmSink, error) {
		s := &memSink{format: f, opened: now()}
		out.mu.Lock()
		out.sinks = append(out.sinks, s)
		out.mu.Unlock()
		return s, nil
	}
	p := newPCMPlayer(log.New(io.Discard, "", 0), open, now, func(server int64) int64 { return server }, testLeadUS)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return p, out, now
}

// frames makes n stereo frames whose bytes tell them apart: the frame number,
// from start on, in every byte of the frame.
func frames(start, n int) []byte {
	b := make([]byte, 0, n*4)
	for i := 0; i < n; i++ {
		v := byte(start + i + 1) // never zero, so that silence can be told from audio
		b = append(b, v, v, v, v)
	}
	return b
}

const frames20ms = 960 // 20 ms at 48 kHz

// endsWith reports whether what was written ends with rest and starts with
// some of the end of the first chunk: the start may drop the first frames of
// a chunk that is a few microseconds late.
func endsWith(out *testOutput, first, rest []byte) bool {
	s := out.last()
	if s == nil {
		return false
	}
	got := s.written()
	if len(got) < len(rest) || !bytes.HasSuffix(got, rest) {
		return false
	}
	head := got[:len(got)-len(rest)]
	return len(head) > 0 && len(head) <= len(first) && bytes.HasSuffix(first, head)
}

func (p *pcmPlayer) pushAt(ts int64, data []byte) {
	p.Push(audioChunk{timestamp: ts, data: data, format: stereo48})
}

func TestOutputStartsAtTheTimeOfTheFirstFrameMinusTheLead(t *testing.T) {
	p, out, now := newTestPCMPlayer(t)
	ts := now() + 150_000
	p.pushAt(ts, frames(0, frames20ms))
	waitFor(t, "the output to open", func() bool { return out.last() != nil })
	if d := out.last().opened - (ts - testLeadUS); d < -10_000 || d > 40_000 {
		t.Errorf("the output opened %d µs from when it should (lead %d µs)", d, testLeadUS)
	}
	waitFor(t, "the first chunk to be written", func() bool { return len(out.last().written()) > 0 })
}

func TestContiguousChunksAreWrittenWithoutChange(t *testing.T) {
	p, out, now := newTestPCMPlayer(t)
	ts := now() + 60_000
	a, b := frames(0, frames20ms), frames(frames20ms, frames20ms)
	p.pushAt(ts, a)
	p.pushAt(ts+20_000, b)
	waitFor(t, "both chunks, unchanged", func() bool { return endsWith(out, a, b) })
	if len(out.all()) != 1 {
		t.Errorf("%d outputs opened, want one", len(out.all()))
	}
}

func TestLeadingFramesOfAChunkThatIsAlreadyLateAreDropped(t *testing.T) {
	p, out, now := newTestPCMPlayer(t)
	n := 4800 // 100 ms
	// the first frame was due 10 ms ago, and the output needs the lead of 20 ms
	p.pushAt(now()-10_000+testLeadUS-testLeadUS, frames(0, n))
	waitFor(t, "audio", func() bool { return out.last() != nil && len(out.last().written()) > 0 })
	got := len(out.last().written()) / 4
	late := (10_000 + testLeadUS) * 48 / 1000 // frames that are late when it starts
	if got > n-late+200 || got < n-late-600 {
		t.Errorf("%d frames written, want about %d (late part dropped)", got, n-late)
	}
}

func TestAChunkThatIsOverBeforeTheOutputStartsIsSkipped(t *testing.T) {
	p, out, now := newTestPCMPlayer(t)
	p.pushAt(now()-500_000, frames(0, frames20ms))
	time.Sleep(150 * time.Millisecond)
	if out.last() != nil {
		t.Error("no output must be started for audio that is long over")
	}
}

func TestAGapIsFilledWithSilence(t *testing.T) {
	p, out, now := newTestPCMPlayer(t)
	ts := now() + 60_000
	a, b := frames(0, frames20ms), frames(frames20ms, frames20ms)
	p.pushAt(ts, a)
	p.pushAt(ts+20_000+100_000, b) // 100 ms later than the end of a
	waitFor(t, "audio after the gap", func() bool {
		s := out.last()
		return s != nil && bytes.HasSuffix(s.written(), b) && len(s.written()) > len(b)
	})
	got := out.last().written()
	before := got[:len(got)-len(b)]
	zeros := 0
	for i := len(before) - 1; i >= 0 && before[i] == 0; i-- {
		zeros++
	}
	if frames := zeros / 4; frames < 4798 || frames > 4802 { // 100 ms, give or take the rounding of a frame
		t.Errorf("%d frames of silence, want 4800 (100 ms)", frames)
	}
}

func TestSmallDriftIsCorrectedByRepeatingTheFirstFrame(t *testing.T) {
	p, out, now := newTestPCMPlayer(t)
	ts := now() + 60_000
	a, b := frames(0, frames20ms), frames(frames20ms, frames20ms)
	p.pushAt(ts, a)
	p.pushAt(ts+20_000+10_000, b) // 10 ms later than the audio written so far reaches it
	// at most 0.5 % of 960 frames: 4 frames
	want := append(bytes.Repeat(b[:4], 4), b...)
	waitFor(t, "4 repeated frames in front of the second chunk", func() bool { return endsWith(out, a, want) })
}

func TestSmallLagIsCorrectedByLeavingFramesOut(t *testing.T) {
	p, out, now := newTestPCMPlayer(t)
	ts := now() + 60_000
	a, b := frames(0, frames20ms), frames(frames20ms, frames20ms)
	p.pushAt(ts, a)
	p.pushAt(ts+20_000-10_000, b) // due 10 ms before the audio written so far ends
	waitFor(t, "the second chunk without its first 4 frames", func() bool { return endsWith(out, a, b[4*4:]) })
}

func TestAChunkThatIsMuchTooLateIsDropped(t *testing.T) {
	p, out, now := newTestPCMPlayer(t)
	ts := now() + 60_000
	a, b, c := frames(0, frames20ms), frames(frames20ms, frames20ms), frames(2*frames20ms, frames20ms)
	p.pushAt(ts, a)
	p.pushAt(ts+20_000-200_000, b) // 200 ms late: all of it
	p.pushAt(ts+20_000, c)         // and the next one is on time again
	waitFor(t, "the third chunk right after the first, the late one left out", func() bool { return endsWith(out, a, c) })
}

func TestClearStopsTheOutputAndTheNextChunkStartsAgain(t *testing.T) {
	p, out, now := newTestPCMPlayer(t)
	p.pushAt(now()+50_000, frames(0, frames20ms))
	waitFor(t, "the first output", func() bool { return out.last() != nil && len(out.last().written()) > 0 })
	first := out.last()
	p.Clear()
	waitFor(t, "the output to close", first.isClosed)
	p.pushAt(now()+50_000, frames(100, frames20ms))
	waitFor(t, "a second output", func() bool { return len(out.all()) == 2 })
	waitFor(t, "audio on it", func() bool { return len(out.last().written()) > 0 })
}

func TestClearThrowsAwayWhatIsQueued(t *testing.T) {
	p, out, now := newTestPCMPlayer(t)
	far := now() + 600_000 // the player waits for this one, the others queue behind it
	p.pushAt(far, frames(0, frames20ms))
	p.pushAt(far+20_000, frames(1, frames20ms))
	p.pushAt(far+40_000, frames(2, frames20ms))
	time.Sleep(30 * time.Millisecond)
	p.Clear()
	time.Sleep(100 * time.Millisecond)
	if out.last() != nil {
		t.Error("nothing may be played after Clear")
	}
}

func TestClearFromKeepsEarlierChunksOnly(t *testing.T) {
	p, out, now := newTestPCMPlayer(t)
	ts := now() + 120_000
	a, b := frames(0, frames20ms), frames(frames20ms, frames20ms)
	p.pushAt(ts, a)
	p.pushAt(ts+20_000, b)
	p.pushAt(ts+40_000, frames(2*frames20ms, frames20ms))
	p.pushAt(ts+60_000, frames(3*frames20ms, frames20ms))
	p.ClearFrom(ts + 40_000)
	waitFor(t, "the first two chunks", func() bool { return endsWith(out, a, b) })
	time.Sleep(80 * time.Millisecond) // the cleared ones must not follow
	if !endsWith(out, a, b) {
		t.Errorf("%d bytes written, want the first two chunks only", len(out.last().written()))
	}
}

func TestAnotherFormatRestartsTheOutput(t *testing.T) {
	p, out, now := newTestPCMPlayer(t)
	ts := now() + 60_000
	p.Push(audioChunk{timestamp: ts, data: frames(0, frames20ms), format: stereo48})
	waitFor(t, "the first output", func() bool { return out.last() != nil && len(out.last().written()) > 0 })
	p.Push(audioChunk{timestamp: ts + 20_000, data: frames(0, 882), format: stereo44})
	waitFor(t, "an output for the new format", func() bool { return len(out.all()) == 2 && out.last().format == stereo44 })
	if !out.all()[0].isClosed() {
		t.Error("the output of the old format must be closed")
	}
}

func TestOutputDelayMovesTheStart(t *testing.T) {
	p, out, now := newTestPCMPlayer(t)
	p.SetOutputDelay(80_000)
	ts := now() + 250_000
	p.pushAt(ts, frames(0, frames20ms))
	waitFor(t, "the output", func() bool { return out.last() != nil })
	// the sound leaves the device 80 ms late, so writing starts 80 ms earlier
	if d := out.last().opened - (ts - 80_000 - testLeadUS); d < -10_000 || d > 40_000 {
		t.Errorf("opened %d µs from the expected start", d)
	}
}

func TestPlayerClosesTheOutputWhenItStops(t *testing.T) {
	begin := time.Now()
	now := func() int64 { return time.Since(begin).Microseconds() }
	out := &testOutput{}
	open := func(f pcmFormat) (pcmSink, error) {
		s := &memSink{format: f}
		out.mu.Lock()
		out.sinks = append(out.sinks, s)
		out.mu.Unlock()
		return s, nil
	}
	p := newPCMPlayer(log.New(io.Discard, "", 0), open, now, func(s int64) int64 { return s }, testLeadUS)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	p.pushAt(now()+30_000, frames(0, frames20ms))
	waitFor(t, "the output", func() bool { return out.last() != nil && len(out.last().written()) > 0 })
	cancel()
	<-done
	if !out.last().isClosed() {
		t.Error("the output must be closed when the player stops")
	}
}

// sampleAt reads the left sample of frame n of 16-bit stereo audio.
func sampleAt(b []byte, n int) int16 { return int16(uint16(b[n*4]) | uint16(b[n*4+1])<<8) }

// loud makes n frames of a constant sample.
func loud(n int, v int16) []byte {
	b := make([]byte, 0, n*4)
	for i := 0; i < n; i++ {
		b = append(b, byte(v), byte(uint16(v)>>8), byte(v), byte(uint16(v)>>8))
	}
	return b
}

func TestMutedAudioIsSilenceInTime(t *testing.T) {
	p, out, now := newTestPCMPlayer(t)
	ts := now() + 60_000
	p.pushAt(ts, loud(frames20ms, 10000))
	waitFor(t, "audio at full level", func() bool { return out.last() != nil && len(out.last().written()) > 0 })
	p.SetMuted(true)
	p.pushAt(ts+20_000, loud(frames20ms, 10000))
	p.pushAt(ts+40_000, loud(frames20ms, 10000))
	waitFor(t, "the muted chunks", func() bool { return len(out.last().written()) >= 3*frames20ms*4-400 })
	got := out.last().written()
	if sampleAt(got, len(got)/4-1) != 0 {
		t.Errorf("last sample = %d, want silence while muted", sampleAt(got, len(got)/4-1))
	}
	// the length is the same as unmuted audio would have: silence is not a gap
	if len(got) < 3*frames20ms*4-400 || len(got) > 3*frames20ms*4 {
		t.Errorf("%d bytes written", len(got))
	}
	p.SetMuted(false)
	if p.Muted() {
		t.Error("unmuting")
	}
}

func TestDuckLowersTheLevelWithARamp(t *testing.T) {
	p, out, now := newTestPCMPlayer(t)
	ts := now() + 60_000
	p.pushAt(ts, loud(frames20ms, 10000))
	waitFor(t, "audio", func() bool { return out.last() != nil && len(out.last().written()) > 0 })
	p.SetDuck(0.5)
	p.pushAt(ts+20_000, loud(frames20ms, 10000))
	p.pushAt(ts+40_000, loud(frames20ms, 10000))
	waitFor(t, "the ducked chunks", func() bool { return len(out.last().written()) >= 3*frames20ms*4-400 })
	got := out.last().written()
	n := len(got) / 4
	if last := sampleAt(got, n-1); last < 4900 || last > 5100 {
		t.Errorf("ducked level = %d, want about 5000", last)
	}
	// the change happens over a chunk: a sample in the middle of the ramp is in between
	mid := n - 2*frames20ms + frames20ms/2
	if v := sampleAt(got, mid); v <= 5100 || v >= 9900 {
		t.Errorf("a sample inside the ramp = %d, want between the levels", v)
	}
	p.SetDuck(7) // out of range stays at full level
	p.mu.Lock()
	d := p.duck
	p.mu.Unlock()
	if d != 1 {
		t.Errorf("duck = %v, want it limited to 1", d)
	}
}
