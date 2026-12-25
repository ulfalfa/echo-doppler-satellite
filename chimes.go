package main

import (
	"log"
	"math"
	"sync/atomic"
	"time"
)

// toneStep is one note of a sound; freq 0 is a pause.
type toneStep struct {
	freq float64 // Hz
	ms   int
}

const toneFadeMS = 8 // a note fades in and out, or it clicks

// renderTones makes stereo 16-bit samples of the steps, at most peak (0..1) loud.
func renderTones(rate int, peak float64, steps []toneStep) []byte {
	ms := func(n int) int { return rate * n / 1000 }
	var out []byte
	put := func(v float64) {
		s := int16(v * math.MaxInt16)
		for range 2 { // both channels
			out = append(out, byte(s), byte(uint16(s)>>8))
		}
	}
	fade := ms(toneFadeMS)
	for _, st := range steps {
		n := ms(st.ms)
		for i := range n {
			if st.freq == 0 {
				put(0)
				continue
			}
			env := 1.0
			if i < fade {
				env = float64(i) / float64(fade)
			} else if n-i < fade {
				env = float64(n-i) / float64(fade)
			}
			put(peak * env * math.Sin(2*math.Pi*st.freq*float64(i)/float64(rate)))
		}
	}
	return out
}

type chimeKind int

const (
	chimeWake   chimeKind = iota // the device listens
	chimeMute                    // the microphone is off
	chimeUnmute                  // the microphone is on again
)

const (
	chimePeak   = 0.35
	chimeLinger = 1500 * time.Millisecond // the sink of the Echo plays about a second behind what is written
	// paplay starts to play only when its buffer is full (sinkLatencyMS), so a sound
	// that is shorter would never be heard: it is followed by this much silence.
	chimePadMS = 4 * sinkLatencyMS
)

// chimePlayer plays the short sounds that answer wake-ups and the mute button.
type chimePlayer struct {
	log *log.Logger
	// openSink is set by the program that has sound; without it the chimes are silent.
	openSink sinkOpener
	linger   time.Duration
	enabled  atomic.Bool
	sounds   map[chimeKind][]byte
}

func newChimePlayer(logger *log.Logger) *chimePlayer {
	c := &chimePlayer{log: logger, linger: chimeLinger, sounds: map[chimeKind][]byte{
		chimeWake:   renderTones(ringRate, chimePeak, []toneStep{{freq: 784, ms: 70}, {freq: 1175, ms: 110}}), // G5, D6: up
		chimeMute:   renderTones(ringRate, chimePeak, []toneStep{{freq: 659, ms: 80}, {freq: 440, ms: 140}}),  // E5, A4: down
		chimeUnmute: renderTones(ringRate, chimePeak, []toneStep{{freq: 440, ms: 80}, {freq: 659, ms: 140}}),  // A4, E5: up
	}}
	c.enabled.Store(true)
	return c
}

// play starts a chime and returns at once.
func (c *chimePlayer) play(kind chimeKind) {
	if c.openSink == nil || !c.enabled.Load() {
		return
	}
	go c.write(c.sounds[kind])
}

func (c *chimePlayer) write(pcm []byte) {
	sink, err := c.openSink(pcmFormat{rate: ringRate, channels: 2, bits: 16})
	if err != nil {
		c.log.Printf("chime: open the sound output: %v", err)
		return
	}
	defer sink.Close() // ends the playback: the sound must have been played by then
	if _, err := sink.Write(append(pcm[:len(pcm):len(pcm)], renderTones(ringRate, 0, []toneStep{{ms: chimePadMS}})...)); err != nil {
		c.log.Printf("chime: play: %v", err)
		return
	}
	time.Sleep(c.linger)
}
