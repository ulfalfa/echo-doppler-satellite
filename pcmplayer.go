package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"sync"
	"time"
)

// pcmFormat is the layout of the audio a Sendspin server sends.
type pcmFormat struct {
	rate, channels, bits int
}

func (f pcmFormat) frameBytes() int { return f.channels * f.bits / 8 }

// audioChunk is one timestamped piece of audio as the server sent it.
type audioChunk struct {
	timestamp int64 // server clock, microseconds: when the first frame is to be heard
	data      []byte
	format    pcmFormat // the format in effect when the chunk arrived
}

// pcmSink takes raw PCM and plays it. Closing it ends the playback at once
// and unblocks a pending Write.
type pcmSink interface {
	io.Writer
	Close() error
}

type sinkOpener func(pcmFormat) (pcmSink, error)

const (
	// Corrections: a drift below the dead band is left alone, one up to the
	// soft limit is corrected by a few frames per chunk (at most 0.5 % of it),
	// and a larger one is corrected at once.
	correctionDeadBand = 500 * time.Microsecond
	correctionSoftMax  = 50 * time.Millisecond
	waitSlice          = 20 * time.Millisecond
	maxQueuedChunks    = 1024
)

// pcmPlayer plays the chunks of a stream at their timestamps. It starts the
// output so that the first frame is heard at its time, and keeps the later
// chunks aligned with the audio already written.
type pcmPlayer struct {
	log  *log.Logger
	open sinkOpener
	now  func() int64 // our clock in microseconds, the one the time filter maps to

	// toLocal converts a server timestamp to our clock.
	toLocal func(server int64) int64
	// leadUS is how long before a frame is heard it has to be written: the
	// latency of the output path.
	leadUS int64

	mu      sync.Mutex
	delayUS int64 // output delay: the output path takes this much longer than the lead says
	muted   bool
	duck    float64 // 1 plays at full level, less is quieter, 0 is silent
	queue   []audioChunk
	gen     uint64 // changes when queued and played audio is thrown away
	sink    pcmSink
	wake    chan struct{}

	// owned by the goroutine of Run
	sinkFormat pcmFormat
	firstPlay  int64   // our clock when the first frame written is heard
	frames     int64   // frames written to the sink since
	gain       float64 // the level the last frame written was played at
}

func newPCMPlayer(logger *log.Logger, open sinkOpener, now func() int64, toLocal func(int64) int64, leadUS int64) *pcmPlayer {
	return &pcmPlayer{log: logger, open: open, now: now, toLocal: toLocal, leadUS: leadUS, duck: 1, wake: make(chan struct{}, 1)}
}

// SetMuted silences the audio without stopping it, so it goes on in time.
func (p *pcmPlayer) SetMuted(muted bool) {
	p.mu.Lock()
	p.muted = muted
	p.mu.Unlock()
}

func (p *pcmPlayer) Muted() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.muted
}

// SetDuck lowers the audio to a level between 0 (silent) and 1 (full), for
// example while the device is talking.
func (p *pcmPlayer) SetDuck(level float64) {
	p.mu.Lock()
	p.duck = min(1, max(0, level))
	p.mu.Unlock()
}

func (p *pcmPlayer) targetGain() float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.muted {
		return 0
	}
	return p.duck
}

// SetOutputDelay tells the player how much later than assumed the sound leaves
// the device, in microseconds.
func (p *pcmPlayer) SetOutputDelay(us int64) {
	p.mu.Lock()
	p.delayUS = us
	p.mu.Unlock()
}

// Push queues a chunk.
func (p *pcmPlayer) Push(c audioChunk) {
	p.mu.Lock()
	if len(p.queue) >= maxQueuedChunks {
		p.mu.Unlock()
		p.log.Printf("audio: queue full, a chunk is dropped")
		return
	}
	p.queue = append(p.queue, c)
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// Clear throws away everything queued and stops the output. The next chunk
// starts the output again on a new timeline.
func (p *pcmPlayer) Clear() {
	p.mu.Lock()
	p.gen++
	p.queue = nil
	sink := p.sink
	p.sink = nil
	p.mu.Unlock()
	if sink != nil {
		_ = sink.Close()
	}
}

// ClearFrom throws away the queued chunks from a server time on and goes on
// with the output. Audio that was already written still plays.
func (p *pcmPlayer) ClearFrom(timestamp int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	kept := p.queue[:0]
	for _, c := range p.queue {
		if c.timestamp < timestamp {
			kept = append(kept, c)
		}
	}
	p.queue = kept
}

func (p *pcmPlayer) generation() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.gen
}

func (p *pcmPlayer) next(ctx context.Context) (audioChunk, uint64, bool) {
	for {
		p.mu.Lock()
		if len(p.queue) > 0 {
			c, gen := p.queue[0], p.gen
			p.queue = p.queue[1:]
			p.mu.Unlock()
			return c, gen, true
		}
		p.mu.Unlock()
		select {
		case <-p.wake:
		case <-ctx.Done():
			return audioChunk{}, 0, false
		}
	}
}

// Run plays until ctx ends.
func (p *pcmPlayer) Run(ctx context.Context) {
	defer p.Clear()
	for {
		c, gen, ok := p.next(ctx)
		if !ok {
			return
		}
		p.feed(ctx, c, gen)
	}
}

// waitUntil sleeps until our clock reaches t. It gives up when the audio was
// cleared in the meantime.
func (p *pcmPlayer) waitUntil(ctx context.Context, gen uint64, t int64) bool {
	for {
		if p.generation() != gen {
			return false
		}
		d := time.Duration(t-p.now()) * time.Microsecond
		if d <= 0 {
			return true
		}
		timer := time.NewTimer(min(d, waitSlice))
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return false
		}
	}
}

func usToFrames(us int64, rate int) int64 { return us * int64(rate) / 1_000_000 }

func framesToUS(frames int64, rate int) int64 { return frames * 1_000_000 / int64(rate) }

func (p *pcmPlayer) outputDelay() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.delayUS
}

func (p *pcmPlayer) feed(ctx context.Context, c audioChunk, gen uint64) {
	fb := c.format.frameBytes()
	if fb == 0 || len(c.data) < fb {
		return
	}
	data := c.data[:len(c.data)/fb*fb]
	heard := p.toLocal(c.timestamp) - p.outputDelay()

	p.mu.Lock()
	running := p.sink != nil && p.sinkFormat == c.format
	p.mu.Unlock()
	if !running {
		p.start(ctx, c.format, data, heard, gen)
		return
	}

	frames := int64(len(data) / fb)
	expected := p.firstPlay + framesToUS(p.frames, c.format.rate)
	errUS := heard - expected // positive: the chunk is due later than the audio already written reaches it
	abs := time.Duration(errUS) * time.Microsecond
	if abs < 0 {
		abs = -abs
	}
	switch {
	case abs <= correctionDeadBand:
	case abs <= correctionSoftMax:
		n := min(usToFrames(abs.Microseconds(), c.format.rate), max(1, frames/200))
		data = p.correct(c.format, data, errUS > 0, n, true, gen)
	default:
		n := usToFrames(abs.Microseconds(), c.format.rate)
		data = p.correct(c.format, data, errUS > 0, n, false, gen)
	}
	p.write(data, c.format, gen)
}

// correct brings a chunk back into line: when it is early (the audio written
// so far ends before the chunk is due) it writes n frames in front, when late
// it leaves n frames out. A soft correction repeats the first frame, which is
// inaudible for a few frames; a large one is a gap of silence.
func (p *pcmPlayer) correct(f pcmFormat, data []byte, early bool, n int64, soft bool, gen uint64) []byte {
	fb := int64(f.frameBytes())
	if !early {
		if n*fb >= int64(len(data)) {
			return nil // the whole chunk is late
		}
		return data[n*fb:]
	}
	pad := make([]byte, n*fb)
	if soft {
		for i := int64(0); i < n; i++ {
			copy(pad[i*fb:], data[:fb])
		}
	}
	p.write(pad, f, gen)
	return data
}

// start waits for the time of the first frame, opens the output and writes
// the chunk, dropping the part that is already too late.
func (p *pcmPlayer) start(ctx context.Context, f pcmFormat, data []byte, heard int64, gen uint64) {
	p.mu.Lock()
	old := p.sink
	p.sink = nil
	p.mu.Unlock()
	if old != nil {
		_ = old.Close() // another format: the output starts again
	}
	if !p.waitUntil(ctx, gen, heard-p.leadUS) {
		return
	}
	fb := f.frameBytes()
	if late := p.now() - (heard - p.leadUS); late > 0 {
		skip := usToFrames(late, f.rate) * int64(fb)
		if skip >= int64(len(data)) {
			return // the chunk is over before the output could start
		}
		data = data[skip:]
		heard += late
	}
	sink, err := p.open(f)
	if err != nil {
		p.log.Printf("audio: %v", err)
		return
	}
	p.mu.Lock()
	if p.gen != gen {
		p.mu.Unlock()
		_ = sink.Close()
		return
	}
	p.sink, p.sinkFormat = sink, f
	p.mu.Unlock()
	p.firstPlay, p.frames, p.gain = heard, 0, p.targetGain()
	p.write(data, f, gen)
}

func (p *pcmPlayer) write(data []byte, f pcmFormat, gen uint64) {
	if len(data) == 0 {
		return
	}
	p.mu.Lock()
	sink := p.sink
	p.mu.Unlock()
	if sink == nil {
		return
	}
	data = p.applyGain(data, f)
	if _, err := sink.Write(data); err != nil {
		if p.generation() == gen {
			p.log.Printf("audio: %v", err)
		}
		return
	}
	p.frames += int64(len(data) / f.frameBytes())
}

// applyGain scales 16-bit samples towards the target level, in a ramp over
// the chunk so that a change does not click. The level stays as it was when
// nothing changes.
func (p *pcmPlayer) applyGain(data []byte, f pcmFormat) []byte {
	target := p.targetGain()
	from := p.gain
	p.gain = target
	if from == 1 && target == 1 || f.bits != 16 {
		return data
	}
	frames := len(data) / f.frameBytes()
	out := make([]byte, len(data))
	for i := 0; i < frames; i++ {
		g := from + (target-from)*float64(i+1)/float64(frames)
		for c := 0; c < f.channels; c++ {
			at := (i*f.channels + c) * 2
			v := int16(uint16(data[at]) | uint16(data[at+1])<<8)
			scaled := uint16(int16(float64(v) * g))
			out[at], out[at+1] = byte(scaled), byte(scaled>>8)
		}
	}
	return out
}

// paplaySink plays through the PulseAudio daemon of the Echo.
type paplaySink struct {
	cmd *exec.Cmd
	in  *os.File // the write end of the pipe to paplay's stdin
}

func (s *paplaySink) Write(b []byte) (int, error) { return s.in.Write(b) }

func (s *paplaySink) Close() error {
	_ = s.in.Close()
	_ = s.cmd.Process.Kill()
	go func() { _ = s.cmd.Wait() }()
	return nil
}

// openPaplay returns an opener that starts paplay for raw 16-bit PCM.
func openPaplay(pulseServer string, latencyMS int) sinkOpener {
	return func(f pcmFormat) (pcmSink, error) {
		if f.bits != 16 {
			return nil, fmt.Errorf("only 16 bit audio is supported, not %d", f.bits)
		}
		r, w, err := os.Pipe()
		if err != nil {
			return nil, fmt.Errorf("make the pipe to paplay: %w", err)
		}
		_ = shrinkPipe(w) // an optimisation: a failure only means more audio waits in the pipe
		cmd := exec.Command("paplay", "--raw", "--format=s16le",
			fmt.Sprintf("--rate=%d", f.rate), fmt.Sprintf("--channels=%d", f.channels),
			fmt.Sprintf("--latency-msec=%d", latencyMS), "--process-time-msec=20",
			"--client-name=echosat", "--stream-name=Sendspin")
		cmd.Env = append(os.Environ(), "PULSE_SERVER="+pulseServer)
		cmd.Stdin = r
		if err := cmd.Start(); err != nil {
			r.Close()
			w.Close()
			return nil, fmt.Errorf("start paplay: %w", err)
		}
		r.Close() // paplay has its own copy
		return &paplaySink{cmd: cmd, in: w}, nil
	}
}
