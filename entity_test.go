package main

import (
	"context"
	"math"
	"reflect"
	"testing"
	"time"
)

func pressButton(key uint32) *pbWriter {
	var w pbWriter
	w.fixed32(1, key)
	return &w
}

func switchCommand(key uint32, on bool) *pbWriter {
	var w pbWriter
	w.fixed32(1, key)
	w.boolean(2, on)
	return &w
}

func numberCommand(key uint32, v float32) *pbWriter {
	var w pbWriter
	w.fixed32(1, key)
	w.float32(2, v)
	return &w
}

func selectCommand(key uint32, state string) *pbWriter {
	var w pbWriter
	w.fixed32(1, key)
	w.str(2, state)
	return &w
}

// subscribeAndReadStates subscribes to states and returns the state payloads
// by entity key.
func subscribeAndReadStates(t *testing.T, sat *satellite, ha *fakeHA) map[uint32]pbMessage {
	t.Helper()
	ha.send(msgSubscribeStates, nil)
	states := map[uint32]pbMessage{}
	for i := 0; i < countStateful(sat); i++ {
		f := <-ha.frames
		m, err := parseMessage(f.payload)
		if err != nil {
			t.Fatal(err)
		}
		states[uint32(m.uvarint(1))] = m
	}
	return states
}

func countStateful(sat *satellite) int {
	n := 0
	for _, e := range sat.entities {
		if msgType, _, _ := e.stateMessage(); msgType != 0 {
			n++
		}
	}
	return n
}

func nextState(t *testing.T, ha *fakeHA, msgType int) pbMessage {
	t.Helper()
	m, err := parseMessage(ha.expect(msgType))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestEntitiesAreListed(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	ha := connectHA(t, sat)
	ha.send(msgListEntitiesRequest, nil)
	want := []struct {
		typ      int
		objectID string
	}{
		{msgListEntitiesLight, "ring"},
		{msgListEntitiesSelect, "led_pattern"},
		{msgListEntitiesSwitch, "mic_mute"},
		{msgListEntitiesNumber, "volume"},
		{msgListEntitiesSensor, "wifi_signal"},
		{msgListEntitiesNumber, "wake_word_cutoff"},
		{msgListEntitiesButton, "restart_echosat"},
		{msgListEntitiesButton, "restart_echo"},
		{msgListEntitiesEvent, "action_button"},
	}
	for _, w := range want {
		m, err := parseMessage(ha.expect(w.typ))
		if err != nil {
			t.Fatal(err)
		}
		if m.str(1) != w.objectID {
			t.Errorf("object_id = %q, want %q", m.str(1), w.objectID)
		}
	}
	ha.expect(msgListEntitiesDone)
}

func TestKeysAreUnique(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	seen := map[uint32]bool{}
	for _, e := range sat.entities {
		if seen[e.entityKey()] {
			t.Errorf("duplicate entity key %#x", e.entityKey())
		}
		seen[e.entityKey()] = true
	}
}

func TestStatesAreReportedOnSubscribe(t *testing.T) {
	plat := &fakePlatform{volume: 80, wifi: -59}
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)
	states := subscribeAndReadStates(t, sat, ha)

	if got := states[ledEntityKey].str(2); got != ledChoiceOff {
		t.Errorf("led state = %q, want the light to be off", got)
	}
	if states[lightEntityKey].boolean(2) {
		t.Error("the light must start off")
	}
	if states[micMuteEntityKey].boolean(2) {
		t.Error("microphone must start unmuted")
	}
	if got := states[volumeEntityKey].float32(2); got != 80 {
		t.Errorf("volume = %v, want 80", got)
	}
	if got := states[wifiSignalEntityKey].float32(2); got != -59 {
		t.Errorf("wifi = %v, want -59", got)
	}
	if got := states[wakeCutoffEntityKey].float32(2); math.Abs(float64(got)-0.97) > 1e-6 {
		t.Errorf("cutoff = %v, want 0.97", got)
	}
}

func TestLEDChoiceSwitchesTheLightAndReportsBothViews(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	ha := connectHA(t, sat)
	subscribeAndReadStates(t, sat, ha)

	ha.send(msgSelectCommand, selectCommand(ledEntityKey, "zzz_comets"))
	lightState := nextState(t, ha, msgLightState)
	if !lightState.boolean(2) || lightState.str(9) != "" && lightState.str(9) != noEffect && lightState.str(9) != "zzz_comets" {
		t.Errorf("light state = on %v, effect %q", lightState.boolean(2), lightState.str(9))
	}
	if got := nextState(t, ha, msgSelectState).str(2); got != "zzz_comets" {
		t.Errorf("select state = %q, want zzz_comets", got)
	}
	if st := sat.light.State(); !st.On || st.Effect != "zzz_comets" {
		t.Errorf("light = %+v, want on with the comets", st)
	}

	ha.send(msgSelectCommand, selectCommand(ledEntityKey, ledChoiceColor))
	waitFor(t, "the plain color", func() bool { st := sat.light.State(); return st.On && st.Effect == "" })
	ha.send(msgSelectCommand, selectCommand(ledEntityKey, ledChoiceOff))
	waitFor(t, "the light to go off", func() bool { return !sat.light.State().On })
}

func TestInvalidCommandsAreIgnored(t *testing.T) {
	plat := &fakePlatform{volume: 50}
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)

	ha.send(msgSelectCommand, selectCommand(ledEntityKey, "rm -rf"))   // unknown pattern
	ha.send(msgSelectCommand, selectCommand(ledEntityKey+100, "off"))  // unknown key
	ha.send(msgNumberCommand, numberCommand(volumeEntityKey, 150))     // out of range
	ha.send(msgSwitchCommand, switchCommand(ledEntityKey, true))       // wrong message type for the entity
	ha.send(msgNumberCommand, numberCommand(wakeCutoffEntityKey, 0.5)) // out of range
	ha.send(msgPingRequest, nil)
	ha.expect(msgPingResponse) // all commands were processed before this
	if sat.light.State().On || len(plat.volumeSet) != 0 || sat.detectors.Cutoff() != 0.97 || sat.mic.Muted() {
		t.Errorf("an invalid command had an effect: light=%+v volume=%v cutoff=%v muted=%v",
			sat.light.State(), plat.volumeSet, sat.detectors.Cutoff(), sat.mic.Muted())
	}
}

func TestMicMuteSwitch(t *testing.T) {
	plat := &fakePlatform{}
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)
	subscribeAndReadStates(t, sat, ha)

	ha.send(msgSwitchCommand, switchCommand(micMuteEntityKey, true))
	if !nextState(t, ha, msgSwitchState).boolean(2) || !sat.mic.Muted() {
		t.Error("microphone should be muted and reported as muted")
	}
	ha.send(msgSwitchCommand, switchCommand(micMuteEntityKey, false))
	if nextState(t, ha, msgSwitchState).boolean(2) || sat.mic.Muted() {
		t.Error("microphone should be unmuted again")
	}
	if calls := plat.micMuteCalls(); len(calls) != 2 || !calls[0] || calls[1] {
		t.Errorf("DSP mute calls = %v, want [true false]", calls)
	}
}

func TestVolumeNumber(t *testing.T) {
	plat := &fakePlatform{volume: 100}
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)
	subscribeAndReadStates(t, sat, ha)

	ha.send(msgNumberCommand, numberCommand(volumeEntityKey, 42.4))
	if got := nextState(t, ha, msgNumberState).float32(2); got != 42 {
		t.Errorf("reported volume = %v, want 42", got)
	}
	if len(plat.volumeSet) != 1 || plat.volumeSet[0] != 42 {
		t.Errorf("volume set = %v, want [42]", plat.volumeSet)
	}
}

func TestWakeCutoffNumber(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	ha := connectHA(t, sat)
	subscribeAndReadStates(t, sat, ha)

	ha.send(msgNumberCommand, numberCommand(wakeCutoffEntityKey, 0.95))
	nextState(t, ha, msgNumberState)
	if got := sat.detectors.Cutoff(); math.Abs(got-0.95) > 1e-9 {
		t.Errorf("cutoff = %v, want 0.95", got)
	}
}

func TestRestartButtons(t *testing.T) {
	plat := &fakePlatform{}
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)

	ha.send(msgButtonCommand, pressButton(restartServiceEntityKey))
	ha.send(msgButtonCommand, pressButton(restartDeviceEntityKey))
	ha.send(msgPingRequest, nil)
	ha.expect(msgPingResponse) // buttons have no state, so the next frame is the ping reply
	plat.mu.Lock()
	defer plat.mu.Unlock()
	if plat.restartedSvc != 1 || plat.restartedDevice != 1 {
		t.Errorf("restarts: service %d, device %d, want 1 and 1", plat.restartedSvc, plat.restartedDevice)
	}
}

func TestSessionPatternDoesNotChangeTheLight(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	sat.setLED("zzz_comets")
	if st := sat.light.State(); st.On {
		t.Errorf("a voice session changed the light: %+v", st)
	}
	if got := sessionLEDs(sat); !reflect.DeepEqual(got, []string{"zzz_comets"}) {
		t.Errorf("session patterns = %v", got)
	}
	sat.setLED(ledOff)
	if got := sessionLEDs(sat); !reflect.DeepEqual(got, []string{"zzz_comets", ledOff}) {
		t.Errorf("session patterns = %v, want the ring handed back", got)
	}
}

func TestSensorsAreRefreshed(t *testing.T) {
	plat := &fakePlatform{wifi: -70}
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)
	subscribeAndReadStates(t, sat, ha)

	plat.mu.Lock()
	plat.wifi = -81
	plat.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go sat.refreshSensors(ctx, 20*time.Millisecond)
	if got := nextState(t, ha, msgSensorState).float32(2); got != -81 {
		t.Errorf("sensor = %v, want -81", got)
	}
}

func TestVolumeBarFillsTheRingFromPositionZero(t *testing.T) {
	white := func(v byte) Color { return Color{v, v, v} }
	empty := volumeBar(0)
	if empty[0] != white(0) || empty[10] != white(0) || empty[11] != white(255) {
		t.Errorf("volume 0 = %v, want only the start marker lit", empty)
	}
	full := volumeBar(100)
	for i := 0; i < ringSegments; i++ {
		if full[i] != white(255) {
			t.Errorf("volume 100: LED %d = %v, want lit", i, full[i])
		}
	}
	half := volumeBar(50) // 5.5 of the 11 LEDs
	if half[4] != white(255) || half[5] != white(128) || half[6] != white(0) || half[11] != white(255) {
		t.Errorf("volume 50 = %v", half)
	}
	if volumeBar(-5) != volumeBar(0) || volumeBar(500) != volumeBar(100) {
		t.Error("a volume outside 0..100 must be limited")
	}
}

func TestTheRingShowsAVolumeChangeAboveEverything(t *testing.T) {
	plat := &fakePlatform{volume: 20}
	sat := newSatelliteForTest(t, plat)
	sat.setLED("zzz_comets") // a voice session is on
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go sat.watchVolume(ctx, 5*time.Millisecond)
	time.Sleep(30 * time.Millisecond)
	plat.mu.Lock()
	plat.volume = 60 // the ring was turned
	plat.mu.Unlock()
	waitFor(t, "the volume bar", func() bool {
		top, _ := sat.ring.top()
		c, _ := top.get()
		return top == sat.notice && c.hasFrame && c.frame == volumeBar(60)
	})
}
