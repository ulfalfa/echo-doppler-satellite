package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sync"
)

// persistedState is what survives a restart of the satellite or the device.
// Pointers mark values that were never set and keep their default.
type persistedState struct {
	MicMuted        bool        `json:"mic_muted"`
	ActiveWakeWords []string    `json:"active_wake_words,omitempty"`
	Light           *lightState `json:"light,omitempty"`
	WakeCutoff      *float64    `json:"wake_cutoff,omitempty"`
	Volume          *int        `json:"volume,omitempty"`
	MicGain         *float64    `json:"mic_gain,omitempty"`
	Chimes          *bool       `json:"chimes,omitempty"`
}

// loadState reads the state file; a missing file is an empty state.
func loadState(path string) (persistedState, error) {
	var st persistedState
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, fmt.Errorf("read state %s: %w", path, err)
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return persistedState{}, fmt.Errorf("parse state %s (delete the file to reset it): %w", path, err)
	}
	return st, nil
}

type stateStore struct {
	path string

	mu    sync.Mutex
	state persistedState
}

func newStateStore(path string, initial persistedState) *stateStore {
	return &stateStore{path: path, state: initial}
}

// update applies change to the state and writes the file.
func (s *stateStore) update(change func(*persistedState)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.state
	change(&next)
	data, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	if err := writeFileAtomic(s.path, data); err != nil {
		return err
	}
	s.state = next
	return nil
}

// writeFileAtomic replaces path in one step, so a power loss leaves either
// the old or the new file.
func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".state-*")
	if err != nil {
		return fmt.Errorf("create temporary state file: %w", err)
	}
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
		return fmt.Errorf("write state %s: %w", path, err)
	}
	return nil
}

// remember saves a change of the persisted state; a failure is logged and
// the change stays in effect until the next restart.
func (s *satellite) remember(change func(*persistedState)) {
	if err := s.store.update(change); err != nil {
		s.log.Printf("state not saved, it will be lost on restart: %v", err)
	}
}

// restoreState applies a saved state at startup, before audio flows.
func restoreState(st persistedState, plat platform, mic *micHub, dets *detectors, defaultWakeWords []string, logger *log.Logger) {
	if st.MicMuted {
		mic.SetMuted(true)
		if err := plat.SetMicMute(true); err != nil {
			logger.Printf("state: microphone not muted in the DSP, only in echosat: %v", err)
		}
		logger.Printf("state: microphone stays muted")
	}
	active := defaultWakeWords
	if st.ActiveWakeWords != nil {
		active = st.ActiveWakeWords
	}
	if err := dets.SetActive(active); err != nil {
		logger.Printf("state: wake words %v not usable (%v), using the defaults %v", active, err, defaultWakeWords)
		if err := dets.SetActive(defaultWakeWords); err != nil {
			logger.Printf("state: default wake words not usable: %v", err)
		}
	} else {
		logger.Printf("state: wake words %v", active)
	}
	if st.WakeCutoff != nil {
		if c := *st.WakeCutoff; c >= wakeCutoffMin && c <= wakeCutoffMax {
			dets.SetCutoff(c)
			logger.Printf("state: wake word cutoff %.2f", c)
		} else {
			logger.Printf("state: saved wake word cutoff %v is outside %v..%v, ignored", c, wakeCutoffMin, wakeCutoffMax)
		}
	}
	if st.MicGain != nil {
		if g := *st.MicGain; g >= micGainMin && g <= micGainMax {
			mic.SetGain(g)
			logger.Printf("state: microphone gain %.1f", g)
		} else {
			logger.Printf("state: saved microphone gain %v is outside %v..%v, ignored", g, micGainMin, micGainMax)
		}
	}
	if st.Volume != nil {
		if err := plat.SetVolume(*st.Volume); err != nil {
			logger.Printf("state: volume %d%% not restored: %v", *st.Volume, err)
		} else {
			logger.Printf("state: volume %d%%", *st.Volume)
		}
	}
}
