package main

import (
	"bufio"
	"bytes"
	"errors"
	"testing"
)

func TestFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	payload := bytes.Repeat([]byte{7}, 300)
	if err := writeFrame(&buf, 106, payload); err != nil {
		t.Fatal(err)
	}
	typ, got, err := readFrame(bufio.NewReader(&buf))
	if err != nil {
		t.Fatal(err)
	}
	if typ != 106 || !bytes.Equal(got, payload) {
		t.Errorf("type=%d len=%d, want 106/300", typ, len(got))
	}
}

func TestFrameEmptyPayload(t *testing.T) {
	var buf bytes.Buffer
	if err := writeFrame(&buf, 7, nil); err != nil {
		t.Fatal(err)
	}
	// Ping request: 00 00 07
	if !bytes.Equal(buf.Bytes(), []byte{0, 0, 7}) {
		t.Errorf("frame = % x, want 00 00 07", buf.Bytes())
	}
	typ, got, err := readFrame(bufio.NewReader(&buf))
	if err != nil || typ != 7 || len(got) != 0 {
		t.Errorf("typ=%d len=%d err=%v", typ, len(got), err)
	}
}

func TestFrameRejectsEncryption(t *testing.T) {
	_, _, err := readFrame(bufio.NewReader(bytes.NewReader([]byte{1, 0, 0})))
	if !errors.Is(err, errEncryptedClient) {
		t.Errorf("err = %v, want errEncryptedClient", err)
	}
}

func TestFrameRejectsOversize(t *testing.T) {
	// preamble 0, size = 2^21 (varint 80 80 80 01)
	_, _, err := readFrame(bufio.NewReader(bytes.NewReader([]byte{0, 0x80, 0x80, 0x80, 0x01})))
	if err == nil {
		t.Error("expected an error for an oversized frame")
	}
}

func TestFrameTruncated(t *testing.T) {
	_, _, err := readFrame(bufio.NewReader(bytes.NewReader([]byte{0, 5, 1, 'a'})))
	if err == nil {
		t.Error("expected an error for a truncated payload")
	}
}
