package main

import (
	"bytes"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
)

type noiseVector struct {
	ServerStaticPriv string `json:"server_static_priv"`
	ClientStaticPriv string `json:"client_static_priv"`
	ClientEphPriv    string `json:"client_eph_priv"`
	Prologue         string `json:"prologue"`
	PSK              string `json:"psk"`
	Payload1         string `json:"payload1"`
	Msg1             string `json:"msg1"`
	Msg2             string `json:"msg2"`
	I2R1             string `json:"i2r_1"`
	I2R2             string `json:"i2r_2"`
	R2I1             string `json:"r2i_1"`
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func privKey(t *testing.T, s string) *ecdh.PrivateKey {
	t.Helper()
	k, err := ecdh.X25519().NewPrivateKey(unhex(t, s))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// The vector was made with the Python noiseprotocol library (initiator and
// responder, fixed ephemeral keys), so this checks the handshake and the
// transport ciphers against an independent implementation.
func TestHandshakeMatchesTheReferenceImplementation(t *testing.T) {
	raw, err := os.ReadFile("testdata/noise_vector.json")
	if err != nil {
		t.Fatal(err)
	}
	var v noiseVector
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	server, client := privKey(t, v.ServerStaticPriv), privKey(t, v.ClientStaticPriv)
	eph := privKey(t, v.ClientEphPriv)
	r := newNoiseResponder(unhex(t, v.Prologue), client, server.PublicKey(), func() (*ecdh.PrivateKey, error) { return eph, nil })

	payload, err := r.ReadMessage1(unhex(t, v.Msg1))
	if err != nil {
		t.Fatalf("message 1: %v", err)
	}
	if !bytes.Equal(payload, unhex(t, v.Payload1)) {
		t.Errorf("payload 1 = %q", payload)
	}
	msg2, send, recv, err := r.WriteMessage2(unhex(t, v.PSK), []byte("{}"))
	if err != nil {
		t.Fatalf("message 2: %v", err)
	}
	if !bytes.Equal(msg2, unhex(t, v.Msg2)) {
		t.Errorf("message 2 = %x\nwant        %x", msg2, unhex(t, v.Msg2))
	}

	// the initiator's first transport message, then the second one
	if pt, err := recv.Decrypt(nil, unhex(t, v.I2R1)); err != nil || string(pt) != "\x00hello from server" {
		t.Errorf("first message from the server: %q, %v", pt, err)
	}
	if pt, err := recv.Decrypt(nil, unhex(t, v.I2R2)); err != nil || string(pt) != "second" {
		t.Errorf("second message from the server: %q, %v", pt, err)
	}
	if ct, err := send.Encrypt(nil, []byte("\x00hello from client")); err != nil || !bytes.Equal(ct, unhex(t, v.R2I1)) {
		t.Errorf("message to the server = %x, %v, want %x", ct, err, unhex(t, v.R2I1))
	}
}

func TestSentinelConstantsMatchTheSpecification(t *testing.T) {
	psk := sha256.Sum256([]byte("sendspin-sentinel-psk-v1"))
	if got := hex.EncodeToString(psk[:]); got != "1b5e24dbc1aed95fc2a5a338a90c05df44bd10f5ec1f4cd66cbf86272767b9d3" {
		t.Errorf("sentinel psk = %s", got)
	}
	if got := pskID(sentinelPSK()); got != "GFsV9tLaSQm9HcFWpKsgYQOr7wFTvNUtkmFwuVz3zoo" {
		t.Errorf("sentinel psk_id = %s", got)
	}
	if _, err := base64.RawURLEncoding.DecodeString(pskID(sentinelPSK())); err != nil {
		t.Error(err)
	}
}

func TestTamperedMessageIsRejected(t *testing.T) {
	raw, _ := os.ReadFile("testdata/noise_vector.json")
	var v noiseVector
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	server, client := privKey(t, v.ServerStaticPriv), privKey(t, v.ClientStaticPriv)
	msg1 := unhex(t, v.Msg1)
	msg1[len(msg1)-1] ^= 1
	r := newNoiseResponder(unhex(t, v.Prologue), client, server.PublicKey(), newEphemeralKey)
	if _, err := r.ReadMessage1(msg1); err == nil {
		t.Error("a changed message must fail authentication")
	}
	// a different prologue (a tampered client/init or server/init) fails too
	r = newNoiseResponder(append(unhex(t, v.Prologue), 'x'), client, server.PublicKey(), newEphemeralKey)
	if _, err := r.ReadMessage1(unhex(t, v.Msg1)); err == nil {
		t.Error("a different prologue must fail the handshake")
	}
	if _, err := r.ReadMessage1([]byte{1, 2, 3}); err == nil {
		t.Error("a message that is too short must fail")
	}
}
