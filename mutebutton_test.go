package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testPollInterval = 10 * time.Millisecond

func startMuteWatcher(t *testing.T, sat *satellite) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go sat.watchMuteButton(ctx, testPollInterval)
}

func TestButtonPressMutesAndReleaseUnmutes(t *testing.T) {
	plat := &fakePlatform{}
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)
	subscribeAndReadStates(t, sat, ha)
	startMuteWatcher(t, sat)
	time.Sleep(3 * testPollInterval) // first reading: button released, nothing to report

	plat.pressMuteButton(true)
	if !nextState(t, ha, msgSwitchState).boolean(2) || !sat.mic.Muted() {
		t.Error("pressing the button must mute and report the switch as on")
	}
	plat.pressMuteButton(false)
	if nextState(t, ha, msgSwitchState).boolean(2) || sat.mic.Muted() {
		t.Error("releasing the button must unmute and report the switch as off")
	}
	if calls := plat.micMuteCalls(); len(calls) != 2 || !calls[0] || calls[1] {
		t.Errorf("DSP mute calls = %v, want [true false]", calls)
	}
	if st, _ := loadState(sat.store.path); st.MicMuted {
		t.Error("the unmuted state must be saved")
	}
}

func TestButtonReleaseOverridesSoftwareMute(t *testing.T) {
	plat := &fakePlatform{}
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)
	subscribeAndReadStates(t, sat, ha)
	startMuteWatcher(t, sat)
	time.Sleep(3 * testPollInterval)

	ha.send(msgSwitchCommand, switchCommand(micMuteEntityKey, true)) // from Home Assistant
	nextState(t, ha, msgSwitchState)
	plat.pressMuteButton(true)
	nextState(t, ha, msgSwitchState)
	plat.pressMuteButton(false) // the user unmutes at the device
	if nextState(t, ha, msgSwitchState).boolean(2) || sat.mic.Muted() {
		t.Error("releasing the button must also clear the software mute")
	}
}

func TestHomeAssistantCanUnmuteWhileButtonIsActive(t *testing.T) {
	plat := &fakePlatform{buttonMuted: true}
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)
	startMuteWatcher(t, sat)
	waitFor(t, "microphone to be muted", func() bool { return sat.mic.Muted() })
	subscribeAndReadStates(t, sat, ha)

	ha.send(msgSwitchCommand, switchCommand(micMuteEntityKey, false))
	if nextState(t, ha, msgSwitchState).boolean(2) || sat.mic.Muted() {
		t.Error("the switch must turn off although the button is active")
	}
	calls := plat.micMuteCalls()
	if len(calls) == 0 || calls[len(calls)-1] {
		t.Errorf("DSP mute calls = %v, want the last one to release the mute", calls)
	}
}

func TestButtonActiveAtStartupMutes(t *testing.T) {
	plat := &fakePlatform{buttonMuted: true}
	sat := newSatelliteForTest(t, plat)
	startMuteWatcher(t, sat)
	waitFor(t, "microphone to be muted", func() bool { return sat.mic.Muted() })
	if st, _ := loadState(sat.store.path); st.MicMuted {
		t.Error("a button that was already active at startup must not be saved as a software mute")
	}
	if calls := plat.micMuteCalls(); len(calls) != 1 || !calls[0] {
		t.Errorf("DSP mute calls = %v, want [true]", calls)
	}
}

func TestMuteButtonErrorIsNotFatal(t *testing.T) {
	plat := &fakePlatform{buttonErr: errors.New("lipc not ready")}
	sat := newSatelliteForTest(t, plat)
	startMuteWatcher(t, sat)
	time.Sleep(5 * testPollInterval)
	if sat.mic.Muted() {
		t.Error("an unreadable button must not mute the microphone")
	}
	plat.mu.Lock()
	plat.buttonErr = nil
	plat.buttonMuted = true
	plat.mu.Unlock()
	waitFor(t, "recovery after the error", func() bool { return sat.mic.Muted() })
}

func TestVolumeRingChangesAreReportedAndSaved(t *testing.T) {
	plat := &fakePlatform{volume: 20}
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)
	subscribeAndReadStates(t, sat, ha)
	reported := make(chan int, 4)
	sat.onVolume = func(v int) { reported <- v }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go sat.watchVolume(ctx, testPollInterval)
	time.Sleep(3 * testPollInterval) // first reading: nothing to report

	plat.mu.Lock()
	plat.volume = 45 // the user turns the ring
	plat.mu.Unlock()
	if got := nextState(t, ha, msgNumberState).float32(2); got != 45 {
		t.Errorf("reported volume = %v, want 45", got)
	}
	st, _ := loadState(sat.store.path)
	if st.Volume == nil || *st.Volume != 45 {
		t.Errorf("saved volume = %v, want 45", st.Volume)
	}
	select {
	case v := <-reported:
		if v != 45 {
			t.Errorf("the music player was told %d, want 45", v)
		}
	case <-time.After(time.Second):
		t.Error("the music player was not told about the new volume")
	}
}

func TestPollChangesReportsErrorsOnce(t *testing.T) {
	var buf bytes.Buffer
	logger := log.New(&buf, "", 0)
	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		pollChanges(ctx, time.Millisecond, logger, "thing", func() (int, error) {
			calls.Add(1)
			return 0, errors.New("not ready")
		}, func(int, bool) {})
	}()
	waitFor(t, "several failed reads", func() bool { return calls.Load() >= 5 })
	cancel()
	<-done // the buffer is only read once the loop has ended
	if n := strings.Count(buf.String(), "not ready"); n != 1 {
		t.Errorf("error logged %d times, want once: %q", n, buf.String())
	}
}
