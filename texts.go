package main

import (
	"sync"
	"unicode/utf8"
)

// maxStateRunes is the longest text that Home Assistant keeps as a state.
const maxStateRunes = 255

// lastTexts is what the last voice turn heard and answered.
type lastTexts struct {
	mu            sync.Mutex
	heard, answer string
}

func (t *lastTexts) heardText() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.heard
}

func (t *lastTexts) answerText() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.answer
}

func (t *lastTexts) setHeard(text string) {
	t.mu.Lock()
	t.heard = truncateRunes(text, maxStateRunes)
	t.mu.Unlock()
}

func (t *lastTexts) setAnswer(text string) {
	t.mu.Lock()
	t.answer = truncateRunes(text, maxStateRunes)
	t.mu.Unlock()
}

func truncateRunes(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	r := []rune(text)
	return string(r[:limit-1]) + "…"
}
