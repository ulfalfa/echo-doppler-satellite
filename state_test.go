package main

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func discardLogger() *log.Logger { return log.New(io.Discard, "", 0) }

func TestLoadStateMissingFileIsEmpty(t *testing.T) {
	st, err := loadState(filepath.Join(t.TempDir(), "none.json"))
	if err != nil || st.MicMuted || st.WakeCutoff != nil || st.Volume != nil {
		t.Errorf("state = %+v, err = %v, want empty state", st, err)
	}
}

func TestLoadStateCorruptFileIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadState(path); err == nil {
		t.Error("a corrupt state file must be reported")
	}
}

func TestStateRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "state.json") // directory is created
	store := newStateStore(path, persistedState{})
	cutoff, volume := 0.95, 42
	if err := store.update(func(st *persistedState) { st.MicMuted = true; st.WakeCutoff = &cutoff }); err != nil {
		t.Fatal(err)
	}
	if err := store.update(func(st *persistedState) { st.Volume = &volume }); err != nil {
		t.Fatal(err)
	}
	got, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if !got.MicMuted || got.WakeCutoff == nil || *got.WakeCutoff != 0.95 || got.Volume == nil || *got.Volume != 42 {
		t.Errorf("loaded %+v, want muted, cutoff 0.95, volume 42 (second update must keep the first)", got)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Errorf("state directory has %d files, want only the state file", len(entries))
	}
}

func TestFailedWriteKeepsOldState(t *testing.T) {
	dir := t.TempDir()
	store := newStateStore(filepath.Join(dir, "state.json"), persistedState{})
	if err := store.update(func(st *persistedState) { st.MicMuted = true }); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o755)
	if os.Geteuid() == 0 {
		t.Skip("permissions are not enforced for root")
	}
	if err := store.update(func(st *persistedState) { st.MicMuted = false }); err == nil {
		t.Error("expected a write error")
	}
	got, err := loadState(filepath.Join(dir, "state.json"))
	if err != nil || !got.MicMuted {
		t.Errorf("state = %+v, err = %v, want the old state (muted) to survive", got, err)
	}
}

func TestRestoreStateAppliesSettings(t *testing.T) {
	cutoff, volume := 0.93, 35
	plat := &fakePlatform{volume: 100}
	hub := newHubForTest()
	dets, _ := newDetectorsForTest(hub)
	restoreState(persistedState{MicMuted: true, WakeCutoff: &cutoff, Volume: &volume, ActiveWakeWords: []string{"alexa", "okay_nabu"}}, plat, hub, dets, []string{"hey_jarvis"}, discardLogger())
	if calls := plat.micMuteCalls(); len(calls) != 1 || !calls[0] {
		t.Errorf("DSP mute calls = %v, want [true]", calls)
	}
	if !hub.Muted() || dets.Cutoff() != 0.93 || len(plat.volumeSet) != 1 || plat.volumeSet[0] != 35 {
		t.Errorf("muted=%v cutoff=%v volume set=%v", hub.Muted(), dets.Cutoff(), plat.volumeSet)
	}
	if got := dets.Active(); !reflect.DeepEqual(got, []string{"alexa", "okay_nabu"}) {
		t.Errorf("active wake words = %v", got)
	}
}

func TestRestoreStateLeavesDefaultsAlone(t *testing.T) {
	plat := &fakePlatform{volume: 100}
	hub := newHubForTest()
	dets, _ := newDetectorsForTest(hub)
	restoreState(persistedState{}, plat, hub, dets, []string{"hey_jarvis"}, discardLogger())
	if hub.Muted() || dets.Cutoff() != 0.97 || len(plat.volumeSet) != 0 {
		t.Errorf("muted=%v cutoff=%v volume set=%v, want defaults", hub.Muted(), dets.Cutoff(), plat.volumeSet)
	}
	if got := dets.Active(); !reflect.DeepEqual(got, []string{"hey_jarvis"}) {
		t.Errorf("active wake words = %v, want the default", got)
	}
}

func TestRestoreStateIgnoresOutOfRangeCutoff(t *testing.T) {
	bad := 0.2
	hub := newHubForTest()
	dets, _ := newDetectorsForTest(hub)
	restoreState(persistedState{WakeCutoff: &bad}, &fakePlatform{}, hub, dets, []string{"hey_jarvis"}, discardLogger())
	if dets.Cutoff() != 0.97 {
		t.Errorf("cutoff = %v, want the recommended 0.97", dets.Cutoff())
	}
}

func TestCommandsArePersisted(t *testing.T) {
	plat := &fakePlatform{volume: 100}
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)

	ha.send(msgSwitchCommand, switchCommand(micMuteEntityKey, true))
	ha.send(msgNumberCommand, numberCommand(volumeEntityKey, 55))
	ha.send(msgNumberCommand, numberCommand(wakeCutoffEntityKey, 0.94))
	ha.send(msgPingRequest, nil)
	ha.expect(msgPingResponse) // the commands were processed before this
	got, err := loadState(sat.store.path)
	if err != nil {
		t.Fatal(err)
	}
	if !got.MicMuted || got.Volume == nil || *got.Volume != 55 || got.WakeCutoff == nil || *got.WakeCutoff != 0.94 {
		t.Errorf("persisted %+v, want muted, volume 55, cutoff 0.94", got)
	}
}
