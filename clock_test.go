package main

import (
	"testing"
	"time"
)

func timeResponse(t time.Time) *pbWriter {
	var w pbWriter
	w.tag(1, wireFixed32)
	w.buf = append(w.buf, byte(t.Unix()), byte(t.Unix()>>8), byte(t.Unix()>>16), byte(t.Unix()>>24))
	return &w
}

func TestClockIsSetFromHomeAssistant(t *testing.T) {
	plat := &fakePlatform{}
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)
	ha.subscribeVoice()

	want := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	ha.send(msgGetTimeResponse, timeResponse(want))
	waitFor(t, "clock to be set", func() bool {
		plat.mu.Lock()
		defer plat.mu.Unlock()
		return len(plat.clock) == 1
	})
	if got := plat.clock[0]; !got.Equal(want) {
		t.Errorf("clock set to %v, want %v", got, want)
	}
}

func TestClockWithinToleranceIsLeftAlone(t *testing.T) {
	plat := &fakePlatform{}
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)
	ha.subscribeVoice()

	ha.send(msgGetTimeResponse, timeResponse(time.Now().Add(2*time.Second)))
	ha.send(msgPingRequest, nil)
	ha.expect(msgPingResponse) // the time response was processed before this
	plat.mu.Lock()
	defer plat.mu.Unlock()
	if len(plat.clock) != 0 {
		t.Errorf("clock was set %d times although it was within tolerance", len(plat.clock))
	}
}
