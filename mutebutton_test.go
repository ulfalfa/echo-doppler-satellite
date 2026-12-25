package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

const testButtonInterval = 10 * time.Millisecond

func startMuteWatcher(t *testing.T, sat *satellite) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go sat.watchMuteButton(ctx, testButtonInterval)
}

func TestButtonPressMutesAndReleaseUnmutes(t *testing.T) {
	plat := &fakePlatform{}
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)
	subscribeAndReadStates(t, sat, ha)
	startMuteWatcher(t, sat)
	time.Sleep(3 * testButtonInterval) // first reading: button released, nothing to report

	plat.pressMuteButton(true)
	if !nextState(t, ha, msgSwitchState).boolean(2) || !sat.mic.Muted() {
		t.Error("pressing the button must mute and report the switch as on")
	}
	plat.pressMuteButton(false)
	if nextState(t, ha, msgSwitchState).boolean(2) || sat.mic.Muted() {
		t.Error("releasing the button must unmute and report the switch as off")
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
	time.Sleep(3 * testButtonInterval)

	ha.send(msgSwitchCommand, switchCommand(micMuteEntityKey, true)) // from Home Assistant
	nextState(t, ha, msgSwitchState)
	plat.pressMuteButton(true)
	nextState(t, ha, msgSwitchState)
	plat.pressMuteButton(false) // the user unmutes at the device
	if nextState(t, ha, msgSwitchState).boolean(2) || sat.mic.Muted() {
		t.Error("releasing the button must also clear the software mute")
	}
}

func TestSoftwareCannotReleaseTheButton(t *testing.T) {
	plat := &fakePlatform{buttonMuted: true}
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)
	startMuteWatcher(t, sat)
	waitFor(t, "button state to be read", func() bool { return sat.mic.ButtonMuted() })
	subscribeAndReadStates(t, sat, ha)

	ha.send(msgSwitchCommand, switchCommand(micMuteEntityKey, false))
	if !nextState(t, ha, msgSwitchState).boolean(2) || !sat.mic.Muted() {
		t.Error("the switch must stay on while the button is active")
	}
}

func TestButtonActiveAtStartupMutes(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{buttonMuted: true})
	startMuteWatcher(t, sat)
	waitFor(t, "microphone to be muted", func() bool { return sat.mic.Muted() })
	if st, _ := loadState(sat.store.path); st.MicMuted {
		t.Error("a button that was already active at startup must not be saved as a software mute")
	}
}

func TestMuteButtonErrorIsNotFatal(t *testing.T) {
	plat := &fakePlatform{buttonErr: errors.New("lipc not ready")}
	sat := newSatelliteForTest(t, plat)
	startMuteWatcher(t, sat)
	time.Sleep(5 * testButtonInterval)
	if sat.mic.Muted() {
		t.Error("an unreadable button must not mute the microphone")
	}
	plat.mu.Lock()
	plat.buttonErr = nil
	plat.buttonMuted = true
	plat.mu.Unlock()
	waitFor(t, "recovery after the error", func() bool { return sat.mic.Muted() })
}
