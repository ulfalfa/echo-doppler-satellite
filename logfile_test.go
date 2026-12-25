package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRotatingLogKeepsOneOldFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "echosat.log")
	l, err := openRotatingLog(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Repeat("x", 39) + "\n" // 40 bytes: two fit, the third rotates
	for i := 0; i < 7; i++ {
		if _, err := l.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	cur, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	old, err := os.ReadFile(path + ".old")
	if err != nil {
		t.Fatalf("no old file: %v", err)
	}
	if len(cur) > 100 || len(old) > 100 {
		t.Errorf("files exceed the limit: current %d, old %d", len(cur), len(old))
	}
	if len(cur) == 0 || len(old) == 0 {
		t.Errorf("current %d, old %d bytes: both must hold history", len(cur), len(old))
	}
}

func TestRotatingLogAppendsToAnExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "echosat.log")
	if err := os.WriteFile(path, []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := openRotatingLog(path, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Write([]byte("after\n")); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != "before\nafter\n" {
		t.Errorf("log = %q", got)
	}
}

func TestRotatingLogFailsOnAnUnwritablePath(t *testing.T) {
	if _, err := openRotatingLog(filepath.Join(t.TempDir(), "missing", "echosat.log"), 100); err == nil {
		t.Error("opening a log in a missing directory must fail")
	}
}
