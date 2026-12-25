package main

import (
	"encoding/base64"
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
