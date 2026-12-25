package main

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"time"
)

const (
	sendspinPath    = "/sendspin"
	sendspinVersion = 1
	// suiteAESGCM is the Noise cipher suite that needs nothing beyond the
	// standard library (the other one is ChaCha20-Poly1305).
	suiteAESGCM = "25519_AESGCM_SHA256"
)

// sendspinPlayer is the Echo as a Sendspin client: Music Assistant finds it
// by mDNS (_sendspin._tcp) and opens the connection to it.
type sendspinPlayer struct {
	log      *log.Logger
	identity *ecdh.PrivateKey
}

// loadIdentity reads the client's static key, or makes a new one: the public
// key is the client's identity towards Music Assistant, so it must survive
// restarts.
func loadIdentity(path string) (*ecdh.PrivateKey, error) {
	curve := ecdh.X25519()
	if raw, err := os.ReadFile(path); err == nil {
		key, err := curve.NewPrivateKey(raw)
		if err != nil {
			return nil, fmt.Errorf("sendspin identity %s is not a valid key (delete it to make a new one): %w", path, err)
		}
		return key, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read sendspin identity %s: %w", path, err)
	}
	key, err := curve.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("make sendspin identity: %w", err)
	}
	if err := writeFileAtomic(path, key.Bytes()); err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, fmt.Errorf("protect sendspin identity %s: %w", path, err)
	}
	return key, nil
}

// clientID is the public key as base64url without padding, 43 characters.
func clientID(key *ecdh.PrivateKey) string {
	return base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes())
}

func (p *sendspinPlayer) serve(ln net.Listener) error {
	mux := http.NewServeMux()
	mux.HandleFunc(sendspinPath, p.handle)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	if err := srv.Serve(ln); err != nil && !errors.Is(err, net.ErrClosed) && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve sendspin: %w", err)
	}
	return nil
}

type sendspinMessage struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

func (p *sendspinPlayer) handle(w http.ResponseWriter, r *http.Request) {
	ws, err := upgradeWebSocket(w, r)
	if err != nil {
		p.log.Printf("sendspin: %s: %v", r.RemoteAddr, err)
		return
	}
	defer ws.conn.Close()
	p.log.Printf("sendspin: connection from %s", ws.RemoteAddr())

	init, err := json.Marshal(sendspinMessage{Type: "client/init", Payload: mustJSON(map[string]any{
		"client_id": clientID(p.identity),
		"version":   sendspinVersion,
		"suite":     suiteAESGCM,
	})})
	if err != nil {
		p.log.Printf("sendspin: encode client/init: %v", err)
		return
	}
	if err := ws.WriteMessage(wsText, init); err != nil {
		p.log.Printf("sendspin: %v", err)
		return
	}
	for {
		op, data, err := ws.ReadMessage()
		if err != nil {
			p.log.Printf("sendspin: connection ended: %v", err)
			return
		}
		if op == wsText {
			p.log.Printf("sendspin: text message: %s", truncate(string(data), 600))
		} else {
			p.log.Printf("sendspin: binary message of %d bytes", len(data))
		}
	}
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("encode %T: %v", v, err)) // only called with plain maps
	}
	return b
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
