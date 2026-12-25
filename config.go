package main

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// sendVoiceConfig answers VoiceAssistantConfigurationRequest: which wake
// words the device offers and which are active.
func (c *clientConn) sendVoiceConfig() error {
	d := c.sat.detectors
	var w pbWriter
	for _, m := range d.Models() {
		var word pbWriter
		word.str(1, m.ID)
		word.str(2, m.Phrase)
		for _, l := range m.Languages {
			word.str(3, l)
		}
		w.message(1, &word)
	}
	for _, id := range d.Active() {
		w.str(2, id)
	}
	w.uvarint(3, uint64(d.MaxActive()))
	return c.send(msgVoiceConfigResponse, &w)
}

// setVoiceConfig applies VoiceAssistantSetConfiguration: the wake words to
// listen for. An invalid choice is logged and ignored.
func (c *clientConn) setVoiceConfig(payload []byte) error {
	fields, err := parseFields(payload)
	if err != nil {
		return fmt.Errorf("parse voice configuration: %w", err)
	}
	ids := []string{}
	for _, f := range fields {
		if f.num == 1 {
			ids = append(ids, string(f.b))
		}
	}
	if err := c.sat.detectors.SetActive(ids); err != nil {
		c.sat.log.Printf("wake words not changed: %v", err)
		return nil
	}
	c.sat.remember(func(st *persistedState) { st.ActiveWakeWords = ids })
	c.sat.log.Printf("active wake words: %s", strings.Join(ids, ", "))
	return nil
}

const announceTimeout = 2 * time.Minute

// announce answers VoiceAssistantAnnounceRequest: play the optional chime
// and the message, then report that playback has finished. When Home
// Assistant asks to start a conversation, the device listens for the answer
// afterwards, as if the wake word had been said.
func (c *clientConn) announce(payload []byte) error {
	m, err := parseMessage(payload)
	if err != nil {
		return fmt.Errorf("parse announcement: %w", err)
	}
	media, chime, startConversation := m.str(1), m.str(3), m.boolean(4)
	go func() {
		if media == "" {
			c.sat.log.Printf("announcement without media ignored")
			if err := c.sendAnnounceFinished(false); err != nil {
				c.sat.log.Printf("announcement: report end: %v", err)
			}
			return
		}
		c.sat.setLED(ledSpeaking)
		c.sat.speak(context.Background(), c, chime, media)
		c.sat.setMusicLevel(1)
		c.sat.setLED(ledOff)
		if !startConversation {
			return
		}
		if c.sat.mic.Muted() {
			c.sat.log.Printf("announcement: microphone is muted, no conversation started")
			return
		}
		c.sat.startVoiceSession("")
	}()
	return nil
}

// playAll plays the given URLs one after the other, skipping empty ones.
func (s *satellite) playAll(ctx context.Context, urls ...string) error {
	for _, u := range urls {
		if u == "" {
			continue
		}
		if err := s.plat.PlayURL(ctx, u); err != nil {
			return err
		}
	}
	return nil
}
