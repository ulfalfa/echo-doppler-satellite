package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"
)

const (
	evKey          = 1   // EV_KEY
	keyHelp        = 138 // KEY_HELP: the action button on top of the Echo
	inputEventSize = 16  // struct input_event of a 32-bit kernel, as on the Echo

	longPressAfter = time.Second
	minPress       = 30 * time.Millisecond // shorter contacts are bounce

	eventPress     = "press"
	eventLongPress = "long_press"
)

// inputEvent is one Linux input event.
type inputEvent struct {
	at    time.Duration // since the epoch, as stamped by the kernel
	typ   uint16
	code  uint16
	value int32
}

func parseInputEvent(b []byte) inputEvent {
	sec := int64(int32(binary.LittleEndian.Uint32(b[0:4])))
	usec := int64(int32(binary.LittleEndian.Uint32(b[4:8])))
	return inputEvent{
		at:    time.Duration(sec)*time.Second + time.Duration(usec)*time.Microsecond,
		typ:   binary.LittleEndian.Uint16(b[8:10]),
		code:  binary.LittleEndian.Uint16(b[10:12]),
		value: int32(binary.LittleEndian.Uint32(b[12:16])),
	}
}

// readInputEvents passes every event to handle until r ends.
func readInputEvents(r io.Reader, handle func(inputEvent)) error {
	buf := make([]byte, inputEventSize)
	for {
		if _, err := io.ReadFull(r, buf); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, os.ErrClosed) || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("read input events: %w", err)
		}
		handle(parseInputEvent(buf))
	}
}

// watchActionButton turns the action button into press and long_press
// events until r ends. The button is wired active low: value 0 is down.
func (s *satellite) watchActionButton(r io.Reader) {
	var downAt time.Duration
	down := false
	err := readInputEvents(r, func(ev inputEvent) {
		if ev.typ != evKey || ev.code != keyHelp {
			return
		}
		switch {
		case ev.value == 0:
			downAt, down = ev.at, true
		case down:
			down = false
			held := ev.at - downAt
			switch {
			case held < minPress:
			case held >= longPressAfter:
				s.actionButton(eventLongPress)
			default:
				s.actionButton(eventPress)
			}
		}
	})
	if err != nil {
		s.log.Printf("action button: %v", err)
	}
}

// actionButton reports the event to Home Assistant; a short press also
// starts a voice session, like saying the wake word, or stops the one that
// is running.
func (s *satellite) actionButton(kind string) {
	s.log.Printf("action button: %s", kind)
	s.fireEvent(actionButtonEntityKey, kind)
	if kind != eventPress {
		return
	}
	if s.timers.stopRinging() {
		return
	}
	if s.stopVoice() {
		s.log.Printf("action button: voice session stopped")
		return
	}
	if s.mic.Muted() {
		s.log.Printf("action button: microphone is muted, no voice session started")
		return
	}
	s.startVoiceSession("")
}
