package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
)

const wakeDrainTimeout = 10 * time.Second

// serveWake accepts the connections that a wake word detector opens when it
// has heard its wake word. A connection only signals the wake-up and names
// the wake word: the audio for Home Assistant comes from the microphone hub,
// so a conversation is not limited to a few seconds.
func (s *satellite) serveWake(ln net.Listener) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("accept wake connection: %w", err)
		}
		go s.handleWake(conn)
	}
}

func (s *satellite) handleWake(conn net.Conn) {
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(wakeDrainTimeout)); err != nil {
		s.log.Printf("wake: set deadline: %v", err)
		return
	}
	r := bufio.NewReader(conn)
	id, err := r.ReadString('\n')
	if err != nil {
		s.log.Printf("wake: detector did not name its wake word: %v", err)
	}
	id = strings.TrimSpace(id)
	phrase := s.detectors.Phrase(id)
	s.log.Printf("wake: %s detected (%s)", phrase, id)
	s.wakeCount.Add(1)
	s.publishKey(wakeCountEntityKey)
	s.startVoiceSession(phrase)
	_, _ = io.Copy(io.Discard, r) // let the detector close the connection
}

// startVoiceSession streams the microphone to Home Assistant in the
// background, as after a wake word or a press of the action button.
func (s *satellite) startVoiceSession(phrase string) {
	sub := s.mic.subscribe()
	go func() {
		conversation := ""
		for {
			followUp, err := s.runVoice(sub, phrase, conversation)
			switch {
			case errors.Is(err, context.Canceled):
				s.log.Printf("voice: session interrupted by a new wake-up")
			case err != nil:
				s.log.Printf("voice: %v", err)
			}
			if err != nil || followUp == "" {
				return
			}
			// Home Assistant asked a question: listen again without a wake word
			s.log.Printf("voice: listening for the answer to the follow-up question")
			conversation = followUp
			sub = s.mic.subscribe()
		}
	}()
}
