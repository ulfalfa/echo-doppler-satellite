package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func writeModel(t *testing.T, dir, id, json string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, id+".json"), []byte(json), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".tflite"), []byte("model"), 0o644); err != nil {
		t.Fatal(err)
	}
}

const jarvisJSON = `{"type":"micro","wake_word":"Hey Jarvis","model":"hey_jarvis.tflite","trained_languages":["en"],"micro":{"probability_cutoff":0.97}}`

func TestLoadWakeWordModels(t *testing.T) {
	dir := t.TempDir()
	writeModel(t, dir, "okay_nabu", `{"wake_word":"Okay Nabu","trained_languages":["en","de"],"micro":{"probability_cutoff":0.9}}`)
	writeModel(t, dir, "hey_jarvis", jarvisJSON)
	models, err := loadWakeWordModels(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || models[0].ID != "hey_jarvis" || models[1].ID != "okay_nabu" {
		t.Fatalf("models = %+v, want hey_jarvis then okay_nabu", models)
	}
	if models[0].Phrase != "Hey Jarvis" || models[0].Cutoff != 0.97 || models[0].Path != filepath.Join(dir, "hey_jarvis.tflite") {
		t.Errorf("hey_jarvis = %+v", models[0])
	}
	if !reflect.DeepEqual(models[1].Languages, []string{"en", "de"}) {
		t.Errorf("languages = %v", models[1].Languages)
	}
}

func TestLoadWakeWordModelsRejectsBrokenDirectories(t *testing.T) {
	empty := t.TempDir()
	if _, err := loadWakeWordModels(empty); err == nil {
		t.Error("an empty directory must be an error")
	}
	noModel := t.TempDir()
	if err := os.WriteFile(filepath.Join(noModel, "x.json"), []byte(jarvisJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadWakeWordModels(noModel); err == nil {
		t.Error("a description without its .tflite file must be an error")
	}
	noCutoff := t.TempDir()
	writeModel(t, noCutoff, "x", `{"wake_word":"X"}`)
	if _, err := loadWakeWordModels(noCutoff); err == nil {
		t.Error("a description without a cutoff must be an error")
	}
}

func startsOf(rec *detectorLog) map[string]float64 {
	out := map[string]float64{}
	for _, s := range rec.snapshot() {
		out[s.id] = s.cutoff
	}
	return out
}

func TestSetActiveStartsAndStopsDetectors(t *testing.T) {
	hub := newHubForTest()
	dets, rec := newDetectorsForTest(hub)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := dets.SetActive([]string{"alexa"}); err != nil {
		t.Fatal(err)
	}
	dets.Start(ctx)
	waitFor(t, "alexa to start", func() bool { return startsOf(rec)["alexa"] == 0.90 })

	if err := dets.SetActive([]string{"hey_jarvis", "okay_nabu"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the new detectors to start", func() bool { s := startsOf(rec); return s["hey_jarvis"] == 0.97 && s["okay_nabu"] == 0.97 })
	waitFor(t, "alexa's microphone subscription to end", func() bool {
		hub.mu.Lock()
		defer hub.mu.Unlock()
		return len(hub.subs) == 2 // only the two active detectors listen
	})
	if got := dets.Active(); !reflect.DeepEqual(got, []string{"hey_jarvis", "okay_nabu"}) {
		t.Errorf("active = %v", got)
	}
}

func TestSetActiveValidates(t *testing.T) {
	dets, _ := newDetectorsForTest(newHubForTest())
	if err := dets.SetActive([]string{"hey_jarvis"}); err != nil {
		t.Fatal(err)
	}
	for name, ids := range map[string][]string{
		"too many":  {"alexa", "hey_jarvis", "okay_nabu"},
		"unknown":   {"computer"},
		"duplicate": {"alexa", "alexa"},
	} {
		if err := dets.SetActive(ids); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if got := dets.Active(); !reflect.DeepEqual(got, []string{"hey_jarvis"}) {
		t.Errorf("a rejected choice changed the active words to %v", got)
	}
	if err := dets.SetActive(nil); err != nil {
		t.Errorf("no active wake word at all must be allowed: %v", err)
	}
}

func TestSetCutoffRestartsDetectorsWithTheNewValue(t *testing.T) {
	hub := newHubForTest()
	dets, rec := newDetectorsForTest(hub)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := dets.SetActive([]string{"hey_jarvis"}); err != nil {
		t.Fatal(err)
	}
	dets.Start(ctx)
	waitFor(t, "first start", func() bool { return len(rec.snapshot()) == 1 })

	dets.SetCutoff(0.93)
	waitFor(t, "restart with the new cutoff", func() bool {
		s := rec.snapshot()
		return len(s) == 2 && s[1].cutoff == 0.93
	})
	if dets.Cutoff() != 0.93 {
		t.Errorf("cutoff = %v, want 0.93", dets.Cutoff())
	}
}

func TestCutoffDefaultsToTheFirstActiveModel(t *testing.T) {
	dets, _ := newDetectorsForTest(newHubForTest())
	if err := dets.SetActive([]string{"alexa", "hey_jarvis"}); err != nil {
		t.Fatal(err)
	}
	if got := dets.Cutoff(); got != 0.90 {
		t.Errorf("cutoff = %v, want alexa's recommended 0.90", got)
	}
}

func TestExecRunnerPassesArgumentsAndAudio(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "detector.sh")
	args, audio := filepath.Join(dir, "args"), filepath.Join(dir, "audio")
	body := "#!/bin/sh\necho \"$@\" > " + args + "\ncat > " + audio + "\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	hub := newHubForTest()
	runner := execRunner{binary: script, host: "127.0.0.1", port: "1338"}
	dets := newDetectors(discardLogger(), hub, testModels, 2, runner.run)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := dets.SetActive([]string{"hey_jarvis"}); err != nil {
		t.Fatal(err)
	}
	dets.Start(ctx)
	waitFor(t, "detector to subscribe", func() bool {
		hub.mu.Lock()
		defer hub.mu.Unlock()
		return len(hub.subs) == 1
	})
	time.Sleep(100 * time.Millisecond) // let the script start reading
	pcm := bytes.Repeat([]byte{1, 2, 3, 4}, micChunkBytes/2)
	hub.dispatch(pcm)
	waitFor(t, "audio to arrive", func() bool {
		data, _ := os.ReadFile(audio)
		return bytes.Equal(data, pcm)
	})
	got, _ := os.ReadFile(args)
	if want := "/m/hey_jarvis.tflite 0.97 127.0.0.1 1338 hey_jarvis"; strings.TrimSpace(string(got)) != want {
		t.Errorf("arguments = %q, want %q", strings.TrimSpace(string(got)), want)
	}
}

func TestDetectorIsRestartedAfterItStops(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "starts")
	script := filepath.Join(dir, "detector.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho x >> "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runner := execRunner{binary: script, host: "127.0.0.1", port: "1"}
	dets := newDetectors(discardLogger(), newHubForTest(), testModels, 2, runner.run)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := dets.SetActive([]string{"alexa"}); err != nil {
		t.Fatal(err)
	}
	dets.Start(ctx)
	waitFor(t, "second start", func() bool {
		data, _ := os.ReadFile(marker)
		return strings.Count(string(data), "x") >= 2
	})
}
