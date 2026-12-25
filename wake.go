package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

const wakeDrainTimeout = 10 * time.Second

// serveWake accepts the connections that the wake word detector opens after
// it has heard the wake word. A connection only signals the wake-up: the
// audio for Home Assistant comes from the microphone hub, so a conversation
// is not limited to the few seconds the detector forwards.
func (s *satellite) serveWake(ln net.Listener) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("accept wake connection: %w", err)
		}
		s.log.Printf("wake: %s detected", s.wakeWord)
		go discardUntilClosed(conn)
		s.startVoiceSession()
	}
}

// startVoiceSession streams the microphone to Home Assistant in the
// background, as after a wake word or a press of the action button.
func (s *satellite) startVoiceSession() {
	sub := s.mic.subscribe()
	go func() {
		if err := s.runVoice(sub); err != nil {
			s.log.Printf("voice: %v", err)
		}
	}()
}

// discardUntilClosed reads and drops what the detector sends, so that it
// never fails on a closed connection, and closes the connection afterwards.
func discardUntilClosed(conn net.Conn) {
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(wakeDrainTimeout)); err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, conn)
}
