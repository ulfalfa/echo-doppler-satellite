package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestDownloadToTemp(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok.mp3":
			w.Write([]byte("ID3-audio"))
		case "/empty.mp3":
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	path, err := downloadToTemp(context.Background(), srv.URL+"/ok.mp3")
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	defer os.Remove(path)
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "ID3-audio" {
		t.Errorf("file content = %q, err = %v", data, err)
	}

	if _, err := downloadToTemp(context.Background(), srv.URL+"/missing.mp3"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("missing file: err = %v, want a 404 error", err)
	}
	if _, err := downloadToTemp(context.Background(), srv.URL+"/empty.mp3"); err == nil {
		t.Error("an empty answer must be an error")
	}
	if _, err := downloadToTemp(context.Background(), "http://127.0.0.1:1/x.mp3"); err == nil {
		t.Error("an unreachable server must be an error")
	}
}

func TestDownloadRejectsOversizedAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := make([]byte, 1<<20)
		for i := 0; i < 17; i++ {
			w.Write(chunk)
		}
	}))
	defer srv.Close()
	if _, err := downloadToTemp(context.Background(), srv.URL); err == nil {
		t.Error("an answer over the size limit must be an error")
	}
}

const pactlListing = `Sink #0
	State: RUNNING
	Name: other-sink
	Volume: 0: 30% 1: 30%
Sink #1
	Name: lab126-sink
	Mute: no
	Volume: 0:  64% 1:  64%
	Base Volume: 100%
`

func TestParseSinkVolume(t *testing.T) {
	got, err := parseSinkVolume(pactlListing, "lab126-sink")
	if err != nil || got != 64 {
		t.Errorf("volume = %d, err = %v, want 64", got, err)
	}
	if _, err := parseSinkVolume(pactlListing, "missing"); err == nil {
		t.Error("unknown sink must be an error")
	}
}

const procWireless = `Inter-| sta-|   Quality        |   Discarded packets               | Missed | WE
 face | tus | link level noise |  nwid  crypt   frag  retry   misc | beacon | 22
 wlan0: 0000   51.  -59.  -256        0      0      0      0      0        0
  p2p0: 0000    0     0     0        0      0      0      0      0        0
`

func TestParseWifiLevel(t *testing.T) {
	got, err := parseWifiLevel(procWireless, "wlan0")
	if err != nil || got != -59 {
		t.Errorf("level = %d, err = %v, want -59", got, err)
	}
	if _, err := parseWifiLevel(procWireless, "wlan9"); err == nil {
		t.Error("unknown interface must be an error")
	}
}

func TestParseMuteState(t *testing.T) {
	for _, c := range []struct {
		in    string
		muted bool
	}{{"7\n", false}, {"6\n", true}, {" 7 ", false}} {
		got, err := parseMuteState(c.in)
		if err != nil || got != c.muted {
			t.Errorf("parseMuteState(%q) = %v, %v, want %v", c.in, got, err, c.muted)
		}
	}
	if _, err := parseMuteState("not a number"); err == nil {
		t.Error("garbage must be an error")
	}
}
