package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

const (
	micChunkBytes  = 1024
	micQueueChunks = 512
	restartDelay   = 2 * time.Second
)

// micHub is the single reader of the microphone stream. It hands the same
// audio to every subscriber: the wake word detectors, which listen all the
// time, and voice sessions.
type micHub struct {
	log       *log.Logger
	softMuted atomic.Bool  // set from Home Assistant or by a button press
	gainMilli atomic.Int32 // volume of the audio for all subscribers, in thousandths: 1000 leaves it as it is
	peak      atomic.Int32 // loudest sample since PeakDB was last read, after the gain

	mu   sync.Mutex
	subs map[*micSub]struct{}
}

func newMicHub(logger *log.Logger) *micHub {
	h := &micHub{log: logger, subs: map[*micSub]struct{}{}}
	h.gainMilli.Store(1000)
	return h
}

// SetGain makes the microphone audio louder (or quieter) for every
// subscriber: the detectors and Home Assistant hear the same.
func (h *micHub) SetGain(factor float64) { h.gainMilli.Store(int32(math.Round(factor * 1000))) }

func (h *micHub) Gain() float64 { return float64(h.gainMilli.Load()) / 1000 }

// PeakDB is the loudest sample since the last call in dB below full scale,
// or micSilenceDB when there was none, as when the microphone is muted.
func (h *micHub) PeakDB() float64 {
	peak := h.peak.Swap(0)
	if peak == 0 {
		return micSilenceDB
	}
	return max(micSilenceDB, 20*math.Log10(float64(peak)/32768))
}

const micSilenceDB = -96.0

// amplify applies the gain to 16-bit little-endian samples in place, with
// clipping instead of wrap-around, and records the loudest sample.
func (h *micHub) amplify(chunk []byte) {
	gain := int64(h.gainMilli.Load())
	var peak int32
	for i := 0; i+1 < len(chunk); i += 2 {
		v := int64(int16(uint16(chunk[i]) | uint16(chunk[i+1])<<8))
		if gain != 1000 {
			v = max(math.MinInt16, min(math.MaxInt16, v*gain/1000))
			chunk[i], chunk[i+1] = byte(v), byte(uint16(v)>>8)
		}
		if a := int32(max(v, -v)); a > peak {
			peak = a
		}
	}
	for old := h.peak.Load(); peak > old && !h.peak.CompareAndSwap(old, peak); old = h.peak.Load() {
	}
}

// SetMuted stops all microphone audio: neither the detector nor a running
// voice session receives anything while muted.
func (h *micHub) SetMuted(muted bool) { h.softMuted.Store(muted) }

func (h *micHub) Muted() bool { return h.softMuted.Load() }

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

// dispatch hands one chunk to all subscribers. A consumer that does not keep
// up loses audio instead of stalling the microphone.
func (h *micHub) dispatch(chunk []byte) {
	if h.Muted() {
		return
	}
	h.amplify(chunk)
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
