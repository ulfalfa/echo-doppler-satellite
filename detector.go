package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// wakeWordModel is one microWakeWord model: NAME.tflite with a NAME.json
// next to it that describes it (the files of ESPHome's model repository).
type wakeWordModel struct {
	ID        string // file name without extension
	Phrase    string // what Home Assistant shows and uses to pick the pipeline
	Languages []string
	Path      string  // the .tflite file
	Cutoff    float64 // recommended detection threshold
}

type modelFile struct {
	Model     string   `json:"model"`
	WakeWord  string   `json:"wake_word"`
	Languages []string `json:"trained_languages"`
	Micro     struct {
		Cutoff float64 `json:"probability_cutoff"`
	} `json:"micro"`
}

// loadWakeWordModels reads all models in dir, sorted by ID.
func loadWakeWordModels(dir string) ([]wakeWordModel, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, fmt.Errorf("list models in %s: %w", dir, err)
	}
	var models []wakeWordModel
	for _, p := range paths {
		id := strings.TrimSuffix(filepath.Base(p), ".json")
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("read model description %s: %w", p, err)
		}
		var mf modelFile
		if err := json.Unmarshal(data, &mf); err != nil {
			return nil, fmt.Errorf("parse model description %s: %w", p, err)
		}
		if mf.WakeWord == "" || mf.Micro.Cutoff <= 0 {
			return nil, fmt.Errorf("model description %s needs wake_word and micro.probability_cutoff", p)
		}
		file := mf.Model
		if file == "" {
			file = id + ".tflite"
		}
		path := filepath.Join(dir, file)
		if _, err := os.Stat(path); err != nil {
			return nil, fmt.Errorf("model file of %s: %w", p, err)
		}
		models = append(models, wakeWordModel{ID: id, Phrase: mf.WakeWord, Languages: mf.Languages, Path: path, Cutoff: mf.Micro.Cutoff})
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("no wake word models in %s (expected NAME.json and NAME.tflite)", dir)
	}
	return models, nil
}

// detectRunner runs one detector until it ends, feeding it microphone audio.
type detectRunner func(ctx context.Context, m wakeWordModel, cutoff float64, audio io.Reader) error

// detectors keeps one detector process running per active wake word. Each
// one is a subscriber of the microphone hub.
type detectors struct {
	log       *log.Logger
	hub       *micHub
	models    []wakeWordModel
	maxActive int
	run       detectRunner

	mu       sync.Mutex
	ctx      context.Context // nil until Start
	active   []string        // wanted wake words, in order
	cancels  map[string]context.CancelFunc
	override *float64 // threshold chosen by the user, for all models
}

func newDetectors(logger *log.Logger, hub *micHub, models []wakeWordModel, maxActive int, run detectRunner) *detectors {
	return &detectors{log: logger, hub: hub, models: models, maxActive: maxActive, run: run, cancels: map[string]context.CancelFunc{}}
}

func (d *detectors) Models() []wakeWordModel { return d.models }

func (d *detectors) MaxActive() int { return d.maxActive }

func (d *detectors) model(id string) (wakeWordModel, bool) {
	for _, m := range d.models {
		if m.ID == id {
			return m, true
		}
	}
	return wakeWordModel{}, false
}

// Phrase returns the spoken name of a wake word, or "" if it is unknown.
func (d *detectors) Phrase(id string) string {
	m, _ := d.model(id)
	return m.Phrase
}

func (d *detectors) Active() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.active...)
}

// SetActive chooses the wake words to listen for.
func (d *detectors) SetActive(ids []string) error {
	if len(ids) > d.maxActive {
		return fmt.Errorf("%d wake words requested, at most %d can be active", len(ids), d.maxActive)
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if _, ok := d.model(id); !ok {
			return fmt.Errorf("unknown wake word %q", id)
		}
		if seen[id] {
			return fmt.Errorf("wake word %q listed twice", id)
		}
		seen[id] = true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.active = append([]string(nil), ids...)
	d.applyLocked()
	return nil
}

// Start launches the detectors of the active wake words and keeps the set
// in sync with later changes until ctx ends.
func (d *detectors) Start(ctx context.Context) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ctx = ctx
	d.applyLocked()
}

// SetCutoff overrides the recommended threshold of all models and restarts
// the running detectors, which read it at start.
func (d *detectors) SetCutoff(cutoff float64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.override = &cutoff
	for id, cancel := range d.cancels {
		cancel()
		delete(d.cancels, id)
	}
	d.applyLocked()
}

// Cutoff is the threshold in use: the user's, or the first active model's.
func (d *detectors) Cutoff() float64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.override != nil {
		return *d.override
	}
	if len(d.active) > 0 {
		if m, ok := d.model(d.active[0]); ok {
			return m.Cutoff
		}
	}
	return d.models[0].Cutoff
}

func (d *detectors) cutoffFor(m wakeWordModel) float64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.override != nil {
		return *d.override
	}
	return m.Cutoff
}

// applyLocked makes the running detectors match the active list.
func (d *detectors) applyLocked() {
	if d.ctx == nil {
		return
	}
	want := map[string]bool{}
	for _, id := range d.active {
		want[id] = true
	}
	for id, cancel := range d.cancels {
		if !want[id] {
			cancel()
			delete(d.cancels, id)
		}
	}
	for _, id := range d.active {
		if _, running := d.cancels[id]; running {
			continue
		}
		m, _ := d.model(id)
		ctx, cancel := context.WithCancel(d.ctx)
		d.cancels[id] = cancel
		go d.supervise(ctx, m)
	}
}

// supervise restarts one detector whenever it stops, until ctx ends.
func (d *detectors) supervise(ctx context.Context, m wakeWordModel) {
	for ctx.Err() == nil {
		sub := d.hub.subscribe()
		err := d.run(ctx, m, d.cutoffFor(m), sub)
		sub.Close()
		if ctx.Err() != nil {
			return
		}
		d.log.Printf("detector %s stopped: %v, restarting", m.ID, err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(restartDelay):
		}
	}
}

// execRunner starts the detector program as: binary model cutoff host port id.
// The program reads 16 kHz mono s16 audio on stdin and connects to host:port
// when it hears the wake word.
type execRunner struct {
	binary string
	host   string
	port   string
}

func (r execRunner) run(ctx context.Context, m wakeWordModel, cutoff float64, audio io.Reader) error {
	cmd := exec.CommandContext(ctx, r.binary, m.Path, strconv.FormatFloat(cutoff, 'f', 2, 64), r.host, r.port, m.ID)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("detector stdin: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", r.binary, err)
	}
	done := make(chan struct{})
	go func() {
		buf := make([]byte, micChunkBytes)
		for {
			n, err := audio.Read(buf)
			if n > 0 {
				if _, werr := stdin.Write(buf[:n]); werr != nil {
					return
				}
			}
			select {
			case <-done:
				return
			default:
			}
			if err != nil {
				return
			}
		}
	}()
	err = cmd.Wait()
	close(done)
	if err != nil {
		return fmt.Errorf("%s: %w", r.binary, err)
	}
	return fmt.Errorf("%s exited", r.binary)
}
