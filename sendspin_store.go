package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"sync"
)

// What the player remembers about pairing: its own pairing PSK, which is the
// secret behind the pairing token, and one record per paired server holding
// the long-term PSK that pairing produced.

const (
	maxPairingRecords = 8 // the specification asks for at least 5

	pskCategoryPairing  = "pr"
	pskCategoryLongTerm = "lt"
	pskCategorySentinel = "sn"
)

type pairingRecord struct {
	ServerID string `json:"server_id"`
	PSK      string `json:"psk"` // 32 bytes, base64url
}

type storedPairing struct {
	PairingPSK string          `json:"pairing_psk"`
	Records    []pairingRecord `json:"records"`
	// OutputDelayMS is how much later than assumed the sound leaves the
	// Echo; the operator sets it to line it up with other players.
	OutputDelayMS int `json:"output_delay_ms,omitempty"`
}

type sendspinStore struct {
	path string

	mu   sync.Mutex
	data storedPairing
}

// openSendspinStore reads the store, or makes it with a new pairing PSK.
func openSendspinStore(path string) (*sendspinStore, error) {
	st := &sendspinStore{path: path}
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(raw, &st.data); err != nil {
			return nil, fmt.Errorf("parse %s (delete it to pair again): %w", path, err)
		}
		if b, err := base64.RawURLEncoding.DecodeString(st.data.PairingPSK); err != nil || len(b) != 32 {
			return nil, fmt.Errorf("%s holds no valid pairing PSK (delete it to start over)", path)
		}
		return st, nil
	case errors.Is(err, fs.ErrNotExist):
		psk := make([]byte, 32)
		if _, err := rand.Read(psk); err != nil {
			return nil, fmt.Errorf("make the pairing PSK: %w", err)
		}
		st.data.PairingPSK = base64.RawURLEncoding.EncodeToString(psk)
		if err := st.saveLocked(); err != nil {
			return nil, err
		}
		return st, nil
	}
	return nil, fmt.Errorf("read %s: %w", path, err)
}

func (st *sendspinStore) saveLocked() error {
	raw, err := json.MarshalIndent(st.data, "", "  ")
	if err != nil {
		return fmt.Errorf("encode pairing records: %w", err)
	}
	if err := writeFileAtomic(st.path, raw); err != nil {
		return err
	}
	if err := os.Chmod(st.path, 0o600); err != nil {
		return fmt.Errorf("protect %s: %w", st.path, err)
	}
	return nil
}

func decodePSK(s string) ([]byte, bool) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	return b, err == nil && len(b) == 32
}

func (st *sendspinStore) PairingPSK() []byte {
	st.mu.Lock()
	defer st.mu.Unlock()
	b, _ := decodePSK(st.data.PairingPSK)
	return b
}

// Match finds the PSK a server refers to by category and id. For a
// long-term PSK it also says which server it belongs to.
func (st *sendspinStore) Match(category, id string) (psk []byte, serverID string, ok bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	switch category {
	case pskCategoryPairing:
		if p, valid := decodePSK(st.data.PairingPSK); valid && pskID(p) == id {
			return p, "", true
		}
	case pskCategoryLongTerm:
		for _, r := range st.data.Records {
			if p, valid := decodePSK(r.PSK); valid && pskID(p) == id {
				return p, r.ServerID, true
			}
		}
	}
	return nil, "", false
}

// AddRecord keeps the long-term PSK of a server, replacing an older one of
// the same server and dropping the oldest record beyond the limit.
func (st *sendspinStore) AddRecord(serverID string, psk []byte) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	kept := st.data.Records[:0:0]
	for _, r := range st.data.Records {
		if r.ServerID != serverID {
			kept = append(kept, r)
		}
	}
	kept = append(kept, pairingRecord{ServerID: serverID, PSK: base64.RawURLEncoding.EncodeToString(psk)})
	if len(kept) > maxPairingRecords {
		kept = kept[len(kept)-maxPairingRecords:]
	}
	st.data.Records = kept
	return st.saveLocked()
}

// RemoveRecord forgets the record with this long-term PSK.
func (st *sendspinStore) RemoveRecord(psk []byte) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	kept := st.data.Records[:0:0]
	for _, r := range st.data.Records {
		if p, valid := decodePSK(r.PSK); valid && subtle.ConstantTimeCompare(p, psk) == 1 {
			continue
		}
		kept = append(kept, r)
	}
	st.data.Records = kept
	return st.saveLocked()
}

func (st *sendspinStore) RecordCount() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	return len(st.data.Records)
}

// pairingToken is what the operator enters into the server: the client's
// public key and the pairing PSK in one string (token version 0).
func pairingToken(clientKey, pairingPSK []byte) string {
	body := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(append(append([]byte(nil), clientKey...), pairingPSK...))
	return "SP:0" + strings.ReplaceAll(body, "2", "9")
}

// parsePairingToken reads a token leniently: spaces, case and a missing "SP:"
// are tolerated.
func parsePairingToken(token string) (clientKey, pairingPSK []byte, err error) {
	t := strings.ToUpper(strings.TrimSpace(token))
	t = strings.TrimPrefix(t, "SP:")
	if t == "" || t[0] != '0' {
		return nil, nil, errors.New("pairing token: unknown version")
	}
	body := strings.ReplaceAll(t[1:], "9", "2")
	if pad := len(body) % 8; pad != 0 {
		body += strings.Repeat("=", 8-pad)
	}
	raw, err := base32.StdEncoding.DecodeString(body)
	if err != nil {
		return nil, nil, fmt.Errorf("pairing token: %w", err)
	}
	if len(raw) < 64 {
		return nil, nil, errors.New("pairing token: too short")
	}
	return raw[:32], raw[32:64], nil
}

func (st *sendspinStore) OutputDelayMS() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.data.OutputDelayMS
}

func (st *sendspinStore) SetOutputDelayMS(ms int) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.data.OutputDelayMS = ms
	return st.saveLocked()
}
