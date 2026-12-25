package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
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
	softMuted atomic.Bool // set from Home Assistant or by a button press

	mu   sync.Mutex
	subs map[*micSub]struct{}
}

func newMicHub(logger *log.Logger) *micHub {
	return &micHub{log: logger, subs: map[*micSub]struct{}{}}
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
