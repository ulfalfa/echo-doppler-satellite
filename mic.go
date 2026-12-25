package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	micChunkBytes  = 1024
	micQueueChunks = 512
	restartDelay   = 2 * time.Second
)

// micHub is the single reader of the microphone stream. It feeds the wake
// word detector all the time and hands the same audio to whoever subscribed,
// so a voice session is not limited to what the detector forwards.
type micHub struct {
	log           *log.Logger
	detector      chan []byte
	cutoffChanged chan struct{}
	softMuted     atomic.Bool // set from Home Assistant or by a button press
	buttonMuted   atomic.Bool // the mute button on the device is active

	mu     sync.Mutex
	subs   map[*micSub]struct{}
	cutoff float64
}

func newMicHub(logger *log.Logger, cutoff float64) *micHub {
	return &micHub{
		log:           logger,
		detector:      make(chan []byte, micQueueChunks),
		cutoffChanged: make(chan struct{}, 1),
		subs:          map[*micSub]struct{}{},
		cutoff:        cutoff,
	}
}

// SetMuted stops all microphone audio: neither the detector nor a running
// voice session receives anything while muted.
func (h *micHub) SetMuted(muted bool) { h.softMuted.Store(muted) }

// SetButtonMuted records the state of the mute button on the device. It
// cannot be changed from software, so it only adds to what SetMuted does.
func (h *micHub) SetButtonMuted(muted bool) { h.buttonMuted.Store(muted) }

func (h *micHub) ButtonMuted() bool { return h.buttonMuted.Load() }

// Muted reports whether audio is blocked, by software or by the button.
func (h *micHub) Muted() bool { return h.softMuted.Load() || h.buttonMuted.Load() }

// SetCutoff changes the detection threshold. The detector reads it at
// start, so it is restarted.
func (h *micHub) SetCutoff(cutoff float64) {
	h.mu.Lock()
	h.cutoff = cutoff
	h.mu.Unlock()
	select {
	case h.cutoffChanged <- struct{}{}:
	default:
	}
}

func (h *micHub) Cutoff() float64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cutoff
}

// micSub is one subscriber's view of the microphone stream.
type micSub struct {
	hub  *micHub
	ch   chan []byte
	done chan struct{}
	once sync.Once
	rest []byte
}

func (h *micHub) subscribe() *micSub {
	s := &micSub{hub: h, ch: make(chan []byte, micQueueChunks), done: make(chan struct{})}
	h.mu.Lock()
	h.subs[s] = struct{}{}
	h.mu.Unlock()
	return s
}

// Read returns microphone audio; after Close it returns io.EOF.
func (s *micSub) Read(p []byte) (int, error) {
	if len(s.rest) == 0 {
		select {
		case b := <-s.ch:
			s.rest = b
		case <-s.done:
			return 0, io.EOF
		}
	}
	n := copy(p, s.rest)
	s.rest = s.rest[n:]
	return n, nil
}

func (s *micSub) Close() error {
	s.once.Do(func() {
		close(s.done)
		s.hub.mu.Lock()
		delete(s.hub.subs, s)
		s.hub.mu.Unlock()
	})
	return nil
}

// dispatch hands one chunk to the detector and all subscribers. A consumer
// that does not keep up loses audio instead of stalling the microphone.
func (h *micHub) dispatch(chunk []byte) {
	if h.Muted() {
		return
	}
	select {
	case h.detector <- chunk:
	default:
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		select {
		case s.ch <- chunk:
		default:
			h.log.Printf("mic: subscriber too slow, dropping audio")
		}
	}
}

// pump reads r until it fails and dispatches every chunk.
func (h *micHub) pump(r io.Reader) error {
	for {
		buf := make([]byte, micChunkBytes)
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			h.dispatch(buf[:n])
		}
		if err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
				return io.EOF
			}
			return fmt.Errorf("read microphone: %w", err)
		}
	}
}

// serveMic reads the microphone FIFO until ctx ends, reopening it when the
// writer goes away.
func (h *micHub) serveMic(ctx context.Context, path string) {
	for ctx.Err() == nil {
		// Opening a FIFO blocks until a writer appears.
		f, err := os.Open(path)
		if err != nil {
			h.log.Printf("mic: open %s: %v", path, err)
		} else {
			go func() {
				<-ctx.Done()
				f.Close()
			}()
			err = h.pump(f)
			f.Close()
			if ctx.Err() == nil {
				h.log.Printf("mic: stream ended: %v", err)
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(restartDelay):
		}
	}
}

// detectorConfig describes the wake word detector child process. It reads
// 16 kHz mono s16 audio on stdin and connects to the wake listener when it
// hears the wake word. It is started as: binary prefix... cutoff suffix...
type detectorConfig struct {
	binary string
	prefix []string
	suffix []string
}

func (c detectorConfig) args(cutoff float64) []string {
	args := append([]string(nil), c.prefix...)
	args = append(args, strconv.FormatFloat(cutoff, 'f', 2, 64))
	return append(args, c.suffix...)
}

// superviseDetector keeps the detector running until ctx ends.
func (h *micHub) superviseDetector(ctx context.Context, cfg detectorConfig) {
	for ctx.Err() == nil {
		err := h.runDetector(ctx, cfg)
		if ctx.Err() != nil {
			return
		}
		h.log.Printf("detector stopped: %v, restarting", err)
		select {
		case <-ctx.Done():
		case <-time.After(restartDelay):
		}
	}
}

func (h *micHub) runDetector(ctx context.Context, cfg detectorConfig) error {
	// a cutoff change ends this run so that the next one picks it up
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	select {
	case <-h.cutoffChanged:
	default:
	}
	cmd := exec.CommandContext(ctx, cfg.binary, cfg.args(h.Cutoff())...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("detector stdin: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", cfg.binary, err)
	}
	h.drainDetectorQueue()
	done := make(chan struct{})
	go func() {
		select {
		case <-h.cutoffChanged:
			cancel()
		case <-done:
		}
	}()
	go func() {
		for {
			select {
			case chunk := <-h.detector:
				if _, err := stdin.Write(chunk); err != nil {
					return
				}
			case <-done:
				return
			}
		}
	}()
	err = cmd.Wait()
	close(done)
	if err != nil {
		return fmt.Errorf("%s: %w", cfg.binary, err)
	}
	return errors.New("detector exited")
}

// drainDetectorQueue drops audio that piled up while no detector ran.
func (h *micHub) drainDetectorQueue() {
	for {
		select {
		case <-h.detector:
		default:
			return
		}
	}
}
