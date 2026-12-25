package main

import (
	"bytes"
	"io"
	"log"
	"math"
	"strings"
	"testing"
	"time"
)

func TestParseSystemStats(t *testing.T) {
	if v, err := parseLoadAvg("1.05 1.11 0.95 1/128 12638\n"); err != nil || v != 1.05 {
		t.Errorf("load = %v, %v", v, err)
	}
	if v, err := parseUptime("1844.40 1579.28\n"); err != nil || v != 1844.4 {
		t.Errorf("uptime = %v, %v", v, err)
	}
	if v, err := parseTemperature("49\n"); err != nil || v != 49 {
		t.Errorf("temperature = %v, %v", v, err)
	}
	meminfo := "MemTotal: 194556 kB\nMemFree:          124840 kB\nBuffers:            3184 kB\nCached:            41076 kB\n"
	if v, err := parseFreeMB(meminfo); err != nil || math.Abs(float64(v)-(124840+3184+41076)/1024.0) > 0.01 {
		t.Errorf("free memory = %v, %v", v, err)
	}
}

func TestParseSystemStatsRejectsGarbage(t *testing.T) {
	if _, err := parseLoadAvg(""); err == nil {
		t.Error("an empty load file must fail")
	}
	if _, err := parseTemperature("warm"); err == nil {
		t.Error("a temperature that is not a number must fail")
	}
	if _, err := parseFreeMB("MemFree: 1 kB\n"); err == nil || !strings.Contains(err.Error(), "lacks") {
		t.Errorf("a meminfo without Buffers and Cached must fail, got %v", err)
	}
}

func samples(vals ...int16) []byte {
	out := make([]byte, 0, len(vals)*2)
	for _, v := range vals {
		out = append(out, byte(v), byte(uint16(v)>>8))
	}
	return out
}

func TestMicGainAmplifiesAndClips(t *testing.T) {
	hub := newMicHub(log.New(io.Discard, "", 0))
	hub.SetGain(2.5)
	chunk := samples(1000, -1000, 20000, -20000)
	hub.amplify(chunk)
	if want := samples(2500, -2500, 32767, -32768); !bytes.Equal(chunk, want) {
		t.Errorf("amplified = %v, want %v", chunk, want)
	}
}

func TestMicGainOfOneLeavesAudioAloneButMeasures(t *testing.T) {
	hub := newMicHub(log.New(io.Discard, "", 0))
	chunk := samples(100, -16384, 5)
	want := append([]byte(nil), chunk...)
	hub.amplify(chunk)
	if !bytes.Equal(chunk, want) {
		t.Error("a gain of 1 changed the audio")
	}
	if got := hub.PeakDB(); math.Abs(got-(-6.02)) > 0.05 {
		t.Errorf("peak = %.2f dB, want -6.02", got)
	}
	if got := hub.PeakDB(); got != micSilenceDB {
		t.Errorf("a second read without audio = %.2f, want %v", got, micSilenceDB)
	}
}

func TestDispatchAppliesGainForSubscribers(t *testing.T) {
	hub := newMicHub(log.New(io.Discard, "", 0))
	sub := hub.subscribe()
	hub.SetGain(2)
	hub.dispatch(samples(1000))
	buf := make([]byte, 2)
	if _, err := io.ReadFull(sub, buf); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf, samples(2000)) {
		t.Errorf("subscriber heard %v, want a doubled sample", buf)
	}
}

func TestMicGainIsRestoredFromTheSavedState(t *testing.T) {
	hub := newMicHub(log.New(io.Discard, "", 0))
	dets, _ := newDetectorsForTest(hub)
	gain := 3.5
	restoreState(persistedState{MicGain: &gain}, &fakePlatform{}, hub, dets, []string{"hey_jarvis"}, log.New(io.Discard, "", 0))
	if hub.Gain() != 3.5 {
		t.Errorf("gain = %v, want 3.5", hub.Gain())
	}
	bad := 40.0
	restoreState(persistedState{MicGain: &bad}, &fakePlatform{}, hub, dets, []string{"hey_jarvis"}, log.New(io.Discard, "", 0))
	if hub.Gain() != 3.5 {
		t.Errorf("a gain outside the range changed the gain to %v", hub.Gain())
	}
}

func TestChimePlaysOnlyWhenEnabled(t *testing.T) {
	c := newChimePlayer(log.New(io.Discard, "", 0))
	c.linger = time.Millisecond
	sink := &fakeSink{closed: make(chan struct{})}
	opened := make(chan struct{}, 4)
	c.openSink = func(pcmFormat) (pcmSink, error) { opened <- struct{}{}; return sink, nil }

	c.enabled.Store(false)
	c.play(chimeWake)
	select {
	case <-opened:
		t.Fatal("a disabled chime opened the sound output")
	case <-time.After(50 * time.Millisecond):
	}

	c.enabled.Store(true)
	c.play(chimeWake)
	padded := len(c.sounds[chimeWake]) + len(renderTones(ringRate, 0, []toneStep{{ms: chimePadMS}}))
	waitFor(t, "the chime to be written", func() bool { return sink.written() == padded })
	select {
	case <-sink.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the sound output stayed open after the chime")
	}
}

func TestEveryChimeHasSound(t *testing.T) {
	c := newChimePlayer(log.New(io.Discard, "", 0))
	for _, k := range []chimeKind{chimeWake, chimeMute, chimeUnmute} {
		if len(c.sounds[k]) == 0 || len(c.sounds[k])%4 != 0 {
			t.Errorf("chime %d has %d bytes", k, len(c.sounds[k]))
		}
	}
	if bytes.Equal(c.sounds[chimeMute], c.sounds[chimeUnmute]) {
		t.Error("mute and unmute sound the same")
	}
}

func TestMuteChimeFollowsTheEntity(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	sink := &fakeSink{closed: make(chan struct{})}
	sat.chimes.linger = time.Millisecond
	sat.chimes.openSink = func(pcmFormat) (pcmSink, error) { return sink, nil }
	sat.muteButtonChanged(true, true)
	waitFor(t, "the mute chime", func() bool { return sink.written() > len(sat.chimes.sounds[chimeMute]) })
}

func TestLastTextsAreCutToWhatHomeAssistantKeeps(t *testing.T) {
	var lt lastTexts
	lt.setHeard(strings.Repeat("ä", 300))
	if got := lt.heardText(); len([]rune(got)) != maxStateRunes || !strings.HasSuffix(got, "…") {
		t.Errorf("heard text has %d runes, want %d ending in an ellipsis", len([]rune(got)), maxStateRunes)
	}
	lt.setAnswer("kurz")
	if lt.answerText() != "kurz" {
		t.Errorf("answer = %q", lt.answerText())
	}
}

func TestTextSensorIsDisabledByDefaultAndReportsText(t *testing.T) {
	e := textSensorEntity{entityMeta: entityMeta{key: 7, objectID: "x", name: "X"}, get: func() string { return "hallo" }}
	typ, w, err := e.listMessage()
	if err != nil || typ != msgListEntitiesTextSensor {
		t.Fatalf("list = %d, %v", typ, err)
	}
	m, err := parseMessage(w.buf)
	if err != nil {
		t.Fatal(err)
	}
	if !m.boolean(6) {
		t.Error("a text sensor must be disabled by default: it can hold private speech")
	}
	typ, w, _ = e.stateMessage()
	m, _ = parseMessage(w.buf)
	if typ != msgTextSensorState || m.str(2) != "hallo" {
		t.Errorf("state = %d %q", typ, m.str(2))
	}
}

func TestStatSensorsReadThePlatform(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	for _, key := range []uint32{loadEntityKey, freeMemoryEntityKey, uptimeEntityKey, temperatureEntityKey} {
		e := sat.entityByKey(key)
		if e == nil {
			t.Fatalf("entity %#x is missing", key)
		}
		if _, _, err := e.stateMessage(); err != nil {
			t.Errorf("entity %#x: %v", key, err)
		}
	}
}
