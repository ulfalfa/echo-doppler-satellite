package main

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestIdentityIsCreatedOnceAndKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "sendspin.key")
	first, err := loadIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	second, err := loadIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	if clientID(first) != clientID(second) {
		t.Error("the identity changed between loads")
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("key file mode = %v, err = %v, want 0600", info.Mode().Perm(), err)
	}
	if len(clientID(first)) != 43 {
		t.Errorf("client id %q has %d characters, want 43", clientID(first), len(clientID(first)))
	}
	raw, err := base64.RawURLEncoding.DecodeString(clientID(first))
	if err != nil || len(raw) != 32 {
		t.Errorf("client id is not a base64url 32-byte key: %v", err)
	}
}

func TestBrokenIdentityFileIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sendspin.key")
	if err := os.WriteFile(path, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadIdentity(path); err == nil {
		t.Error("a key of the wrong size must be reported, not replaced")
	}
}

func TestConnectionIsGreetedWithClientInit(t *testing.T) {
	identity, err := loadIdentity(filepath.Join(t.TempDir(), "k"))
	if err != nil {
		t.Fatal(err)
	}
	p := &sendspinPlayer{log: log.New(io.Discard, "", 0), identity: identity}
	mux := http.NewServeMux()
	mux.HandleFunc(sendspinPath, p.handle)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c, resp := dialWS(t, srv, "")
	_ = resp
	op, payload := c.receive(t)
	if op != wsText {
		t.Fatalf("first message op = %d, want text", op)
	}
	var msg struct {
		Type    string `json:"type"`
		Payload struct {
			ClientID string `json:"client_id"`
			Version  int    `json:"version"`
			Suite    string `json:"suite"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(payload, &msg); err != nil {
		t.Fatal(err)
	}
	if msg.Type != "client/init" || msg.Payload.ClientID != clientID(identity) || msg.Payload.Version != 1 || msg.Payload.Suite != suiteAESGCM {
		t.Errorf("client/init = %s", payload)
	}
}
