package main

import (
	"crypto/ecdh"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

// fakeServer plays Music Assistant's side of a Sendspin connection: it is
// the Noise initiator and speaks the encrypted messages.
type fakeServer struct {
	t    *testing.T
	c    *wsTestClient
	s    *ecdh.PrivateKey
	rs   *ecdh.PublicKey // the player's static key
	hash []byte          // handshake hash of the current session
	send *noiseCipher    // server to player
	recv *noiseCipher    // player to server

	// the player's clock as of its last time request, to tell what the
	// server's time is now
	clientClock int64
	clockAt     time.Time
	offset      int64
}

func newTestPlayer(t *testing.T, volume int, unpaired bool) (*sendspinPlayer, *httptest.Server) {
	p, srv, _ := newTestPlayerWithOutput(t, volume, unpaired)
	return p, srv
}

// newTestPlayerWithOutput also returns the memory the audio is written to.
func newTestPlayerWithOutput(t *testing.T, volume int, unpaired bool) (*sendspinPlayer, *httptest.Server, *testOutput) {
	t.Helper()
	dir := t.TempDir()
	identity, err := loadIdentity(filepath.Join(dir, "key"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := openSendspinStore(filepath.Join(dir, "sendspin.json"))
	if err != nil {
		t.Fatal(err)
	}
	out := &testOutput{}
	cfg := deviceConfig{friendlyName: "Echo Test", macAddress: "AA:BB:CC:DD:EE:FF", model: "Echo", serverInfo: "echosat test"}
	p := &sendspinPlayer{log: log.New(io.Discard, "", 0), identity: identity, cfg: cfg, plat: &fakePlatform{volume: volume}, store: store, unpairedAccess: unpaired,
		openSink: out.open, outputLeadUS: 20_000}
	mux := http.NewServeMux()
	mux.HandleFunc(sendspinPath, p.handle)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return p, srv, out
}

func (f *fakeServer) sendText(msgType string, payload any) []byte {
	f.t.Helper()
	b, err := json.Marshal(sendspinMessage{Type: msgType, Payload: mustJSON(payload)})
	mustNoise(f.t, err)
	f.c.send(f.t, true, wsText, b)
	return b
}

// testInitiator is the server's half of a Noise handshake.
type testInitiator struct {
	ss symmetricState
	e  *ecdh.PrivateKey
	s  *ecdh.PrivateKey
	rs *ecdh.PublicKey
}

// startInitiator makes Noise message 1: e, es, ss.
func startInitiator(t *testing.T, prologue []byte, s *ecdh.PrivateKey, rs *ecdh.PublicKey, payload []byte) (*testInitiator, []byte) {
	t.Helper()
	i := &testInitiator{ss: newSymmetricState(), s: s, rs: rs}
	i.ss.mixHash(prologue)
	i.ss.mixHash(s.PublicKey().Bytes())
	i.ss.mixHash(rs.Bytes())
	var err error
	i.e, err = newEphemeralKey()
	mustNoise(t, err)
	i.ss.mixHash(i.e.PublicKey().Bytes())
	mustNoise(t, i.ss.mixKey(i.e.PublicKey().Bytes()))
	es, err := i.e.ECDH(rs)
	mustNoise(t, err)
	mustNoise(t, i.ss.mixKey(es))
	sse, err := s.ECDH(rs)
	mustNoise(t, err)
	mustNoise(t, i.ss.mixKey(sse))
	ct, err := i.ss.encryptAndHash(payload)
	mustNoise(t, err)
	return i, append(i.e.PublicKey().Bytes(), ct...)
}

// finish reads Noise message 2 (e, ee, se, psk) and splits the ciphers.
func (i *testInitiator) finish(t *testing.T, msg2, psk []byte) (send, recv *noiseCipher, hash []byte) {
	t.Helper()
	re, err := ecdh.X25519().NewPublicKey(msg2[:32])
	mustNoise(t, err)
	i.ss.mixHash(msg2[:32])
	mustNoise(t, i.ss.mixKey(msg2[:32]))
	ee, err := i.e.ECDH(re)
	mustNoise(t, err)
	mustNoise(t, i.ss.mixKey(ee))
	se, err := i.s.ECDH(re)
	mustNoise(t, err)
	mustNoise(t, i.ss.mixKey(se))
	mustNoise(t, i.ss.mixKeyAndHash(psk))
	pt, err := i.ss.decryptAndHash(msg2[32:])
	mustNoise(t, err)
	if string(pt) != "{}" {
		t.Fatalf("payload 2 = %q", pt)
	}
	keys := hkdf(i.ss.ck, nil, 2)
	send, err = newNoiseCipher(keys[0][:])
	mustNoise(t, err)
	recv, err = newNoiseCipher(keys[1][:])
	mustNoise(t, err)
	return send, recv, append([]byte(nil), i.ss.h[:]...)
}

func pskPayload(psk []byte, category string) []byte {
	return mustJSON(map[string]string{"psk_id": pskID(psk), "psk_category": category})
}

// connectFakeServer does the whole handshake with the Sentinel PSK.
func connectFakeServer(t *testing.T, srv *httptest.Server) *fakeServer {
	t.Helper()
	return connectFakeServerWith(t, srv, nil, sentinelPSK(), pskCategorySentinel)
}

// connectFakeServerWith does the handshake as the server with the given
// static key (nil for a new one) and PSK.
func connectFakeServerWith(t *testing.T, srv *httptest.Server, static *ecdh.PrivateKey, psk []byte, category string) *fakeServer {
	t.Helper()
	c, _ := dialWS(t, srv, "")
	f := &fakeServer{t: t, c: c, s: static}
	var err error
	if f.s == nil {
		f.s, err = newEphemeralKey()
		mustNoise(t, err)
	}

	op, initBytes := c.receive(t)
	var init sendspinMessage
	if op != wsText || json.Unmarshal(initBytes, &init) != nil || init.Type != "client/init" {
		t.Fatalf("first message = op %d %s", op, initBytes)
	}
	var ci struct {
		ClientID string `json:"client_id"`
		Version  int    `json:"version"`
		Suite    string `json:"suite"`
	}
	if err := json.Unmarshal(init.Payload, &ci); err != nil || ci.Version != 1 || ci.Suite != suiteAESGCM {
		t.Fatalf("client/init = %s", initBytes)
	}
	clientPub, err := base64.RawURLEncoding.DecodeString(ci.ClientID)
	mustNoise(t, err)
	f.rs, err = ecdh.X25519().NewPublicKey(clientPub)
	mustNoise(t, err)

	serverInit := f.sendText("server/init", map[string]any{"server_id": serverIDOf(f.s), "version": 1})
	ini, msg1 := startInitiator(t, append(append([]byte(nil), initBytes...), serverInit...), f.s, f.rs, pskPayload(psk, category))
	f.sendText("noise/handshake", map[string]string{"data": base64.RawURLEncoding.EncodeToString(msg1)})

	op, raw := c.receive(t)
	var hs struct {
		Type    string `json:"type"`
		Payload struct {
			Data string `json:"data"`
		} `json:"payload"`
	}
	if op != wsText || json.Unmarshal(raw, &hs) != nil || hs.Type != "noise/handshake" {
		t.Fatalf("second message = op %d %s", op, raw)
	}
	msg2, err := base64.RawURLEncoding.DecodeString(hs.Payload.Data)
	mustNoise(t, err)
	f.send, f.recv, f.hash = ini.finish(t, msg2, psk)
	return f
}

func serverIDOf(s *ecdh.PrivateKey) string {
	return base64.RawURLEncoding.EncodeToString(s.PublicKey().Bytes())
}

// rehandshake moves the open connection to another PSK, as the server does
// to start pairing or to use a new long-term PSK.
func (f *fakeServer) rehandshake(psk []byte, category string) {
	f.t.Helper()
	ini, msg1 := startInitiator(f.t, f.hash, f.s, f.rs, pskPayload(psk, category))
	f.sendEncrypted("noise/handshake", map[string]string{"data": base64.RawURLEncoding.EncodeToString(msg1)})
	reply := f.expect("noise/handshake") // still under the old keys
	msg2, err := base64.RawURLEncoding.DecodeString(reply["data"].(string))
	mustNoise(f.t, err)
	f.send, f.recv, f.hash = ini.finish(f.t, msg2, psk)
}

func mustNoise(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (f *fakeServer) sendEncrypted(msgType string, payload any) {
	f.t.Helper()
	body, err := json.Marshal(sendspinMessage{Type: msgType, Payload: mustJSON(payload)})
	mustNoise(f.t, err)
	ct, err := f.send.Encrypt(nil, append([]byte{binaryJSON}, body...))
	mustNoise(f.t, err)
	f.c.send(f.t, true, wsBinary, ct)
}

func (f *fakeServer) receiveEncrypted() (string, map[string]any) {
	f.t.Helper()
	op, data := f.c.receive(f.t)
	if op != wsBinary {
		f.t.Fatalf("op = %d, want a binary message", op)
	}
	plain, err := f.recv.Decrypt(nil, data)
	mustNoise(f.t, err)
	if plain[0] != binaryJSON {
		f.t.Fatalf("binary type %d", plain[0])
	}
	var msg struct {
		Type    string         `json:"type"`
		Payload map[string]any `json:"payload"`
	}
	mustNoise(f.t, json.Unmarshal(plain[1:], &msg))
	return msg.Type, msg.Payload
}

func (f *fakeServer) expect(msgType string) map[string]any {
	f.t.Helper()
	got, payload := f.receiveEncrypted()
	if got != msgType {
		f.t.Fatalf("got %s %v, want %s", got, payload, msgType)
	}
	return payload
}

// answerBurst replies to one burst of time requests.
func (f *fakeServer) answerBurst(offset int64) {
	f.t.Helper()
	for i := 0; i < timeBurstSize; i++ {
		p := f.expect("client/time")
		t1 := int64(p["client_transmitted"].(float64))
		f.clientClock, f.clockAt, f.offset = t1, time.Now(), offset
		f.sendEncrypted("server/time", map[string]int64{
			"client_transmitted": t1, "server_received": t1 + offset + 300, "server_transmitted": t1 + offset + 310,
		})
	}
}

// expectClosed checks that the player ended the connection.
func (f *fakeServer) expectClosed() {
	f.t.Helper()
	var one [1]byte
	if _, err := f.c.br.Read(one[:]); err == nil {
		f.t.Error("the connection should have been closed")
	}
}

func TestPlayerJoinsAndReportsItsState(t *testing.T) {
	_, srv := newTestPlayer(t, 40, true)
	f := connectFakeServer(t, srv)

	f.sendEncrypted("server/hello", map[string]any{"name": "Music Assistant"})
	hello := f.expect("client/hello")
	if hello["name"] != "Echo Test" {
		t.Errorf("name = %v", hello["name"])
	}
	roles, _ := hello["supported_roles"].([]any)
	if len(roles) != 1 || roles[0] != "player@v1" {
		t.Errorf("supported_roles = %v", hello["supported_roles"])
	}
	support := hello["player@v1_support"].(map[string]any)
	formats := support["supported_formats"].([]any)
	first := formats[0].(map[string]any)
	if first["codec"] != "pcm" || first["sample_rate"] != float64(48000) || first["channels"] != float64(2) || first["bit_depth"] != float64(16) {
		t.Errorf("preferred format = %v", first)
	}
	if support["buffer_capacity"].(float64) <= 0 {
		t.Errorf("buffer_capacity = %v", support["buffer_capacity"])
	}
	if _, ok := hello["supported_pair_methods"].(map[string]any)["pairing_psk"]; !ok {
		t.Errorf("supported_pair_methods = %v", hello["supported_pair_methods"])
	}
	if hello["unpaired_access"].(map[string]any)["enabled"] != true {
		t.Errorf("unpaired_access = %v", hello["unpaired_access"])
	}
	info := hello["device_info"].(map[string]any)
	if info["mac_address"] != "aa:bb:cc:dd:ee:ff" {
		t.Errorf("mac_address = %v, want lower case", info["mac_address"])
	}

	f.sendEncrypted("server/activate", map[string]any{"activities": []string{"playback"}, "active_roles": []string{"player@v1"}})
	f.answerBurst(1_000_000)
	state := f.expect("client/state")
	if state["available"] != true {
		t.Errorf("available = %v", state["available"])
	}
	player := state["player"].(map[string]any)
	for _, key := range []string{"output_delay_ms", "required_lead_time_ms", "min_buffer_ms", "supported_commands"} {
		if _, ok := player[key]; !ok {
			t.Errorf("player state lacks %s: %v", key, player)
		}
	}
	if player["volume"] != float64(40) {
		t.Errorf("volume = %v, want 40", player["volume"])
	}
}

func TestNoStateWithoutThePlayerRole(t *testing.T) {
	_, srv := newTestPlayer(t, 40, true)
	f := connectFakeServer(t, srv)
	f.sendEncrypted("server/hello", map[string]any{"name": "Music Assistant"})
	f.expect("client/hello")
	f.sendEncrypted("server/activate", map[string]any{"activities": []string{}, "active_roles": []string{}})
	_ = f.c.conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	var one [1]byte
	if n, err := f.c.br.Read(one[:]); err == nil {
		t.Errorf("the player sent %d bytes although no role is active", n)
	}
}

func TestServerErrorEndsTheConnection(t *testing.T) {
	_, srv := newTestPlayer(t, 40, true)
	c, _ := dialWS(t, srv, "")
	c.receive(t) // client/init
	b, _ := json.Marshal(sendspinMessage{Type: "server/error", Payload: mustJSON(map[string]string{"reason": "unsupported_version"})})
	c.send(t, true, wsText, b)
	var one [1]byte
	if _, err := c.br.Read(one[:]); err == nil {
		t.Error("the connection must be closed after server/error")
	}
}

func TestTamperedHandshakeEndsTheConnection(t *testing.T) {
	_, srv := newTestPlayer(t, 40, true)
	c, _ := dialWS(t, srv, "")
	c.receive(t)
	b, _ := json.Marshal(sendspinMessage{Type: "server/init", Payload: mustJSON(map[string]any{
		"server_id": "gpijZSqrAatC6DmRbAUx_2GK_YPhtI0OTAdA5PDeNw8", "version": 1})})
	c.send(t, true, wsText, b)
	bad, _ := json.Marshal(sendspinMessage{Type: "noise/handshake", Payload: mustJSON(map[string]string{
		"data": base64.RawURLEncoding.EncodeToString(make([]byte, 124))})})
	c.send(t, true, wsText, bad)
	var one [1]byte
	if _, err := c.br.Read(one[:]); err == nil {
		t.Error("a handshake that does not authenticate must end silently")
	}
}

// pairViaToken runs the whole pairing as Music Assistant does it and returns
// the long-term PSK the player offered.
func pairViaToken(t *testing.T, p *sendspinPlayer, srv *httptest.Server, static *ecdh.PrivateKey) (*fakeServer, []byte) {
	t.Helper()
	// the operator copies the token from the device into the server
	_, pairingPSK, err := parsePairingToken(pairingToken(p.identity.PublicKey().Bytes(), p.store.PairingPSK()))
	mustNoise(t, err)

	f := connectFakeServerWith(t, srv, static, sentinelPSK(), pskCategorySentinel)
	f.sendEncrypted("server/hello", map[string]any{"name": "Music Assistant"})
	f.expect("client/hello")
	f.rehandshake(pairingPSK, pskCategoryPairing)
	f.sendEncrypted("server/activate", map[string]any{
		"activities": []string{"pairing"}, "active_roles": []string{}, "pairing": map[string]string{"method": "pairing_psk"},
	})
	init := f.expect("client/pair-init")
	if init["pairing_index"] != float64(1) {
		t.Errorf("pairing_index = %v, want 1", init["pairing_index"])
	}
	fin := f.expect("client/pair-finalize")
	lt, err := base64.RawURLEncoding.DecodeString(fin["long_term_psk"].(string))
	if err != nil || len(lt) != 32 {
		t.Fatalf("long_term_psk = %v", fin["long_term_psk"])
	}
	if p.store.RecordCount() != 0 {
		t.Error("the record must only be kept once the server confirms")
	}
	f.sendEncrypted("server/pair-finalize", map[string]any{})
	f.rehandshake(lt, pskCategoryLongTerm)
	return f, lt
}

func TestPairingWithTheToken(t *testing.T) {
	p, srv := newTestPlayer(t, 40, false)
	f, lt := pairViaToken(t, p, srv, nil)
	if _, server, ok := p.store.Match(pskCategoryLongTerm, pskID(lt)); !ok || server != serverIDOf(f.s) {
		t.Errorf("record for %s not kept: %v %q", serverIDOf(f.s), ok, server)
	}
	// the paired session can play
	f.sendEncrypted("server/activate", map[string]any{"activities": []string{"playback"}, "active_roles": []string{"player@v1"}})
	f.answerBurst(1_000_000)
	f.expect("client/state")
}

func TestPairedServerReconnectsWithItsLongTermKey(t *testing.T) {
	p, srv := newTestPlayer(t, 40, false)
	first, lt := pairViaToken(t, p, srv, nil)
	first.c.conn.Close()

	// a new connection of the same server refers to the long-term key right away
	f := connectFakeServerWith(t, srv, first.s, lt, pskCategoryLongTerm)
	f.sendEncrypted("server/hello", map[string]any{"name": "Music Assistant"})
	f.expect("client/hello")
	f.sendEncrypted("server/activate", map[string]any{"activities": []string{"playback"}, "active_roles": []string{"player@v1"}})
	f.answerBurst(1_000_000)
	f.expect("client/state")
}

func TestLongTermKeyOfAnotherServerFailsTheHandshake(t *testing.T) {
	p, srv := newTestPlayer(t, 40, false)
	first, lt := pairViaToken(t, p, srv, nil)
	first.c.conn.Close()
	// a different server (other static key) refers to the key that belongs to the first one
	c, _ := dialWS(t, srv, "")
	_, initBytes := c.receive(t)
	other, err := newEphemeralKey()
	mustNoise(t, err)
	var ci struct {
		Payload struct {
			ClientID string `json:"client_id"`
		} `json:"payload"`
	}
	mustNoise(t, json.Unmarshal(initBytes, &ci))
	pub, _ := base64.RawURLEncoding.DecodeString(ci.Payload.ClientID)
	rs, err := ecdh.X25519().NewPublicKey(pub)
	mustNoise(t, err)
	serverInit, _ := json.Marshal(sendspinMessage{Type: "server/init", Payload: mustJSON(map[string]any{"server_id": serverIDOf(other), "version": 1})})
	c.send(t, true, wsText, serverInit)
	_, msg1 := startInitiator(t, append(append([]byte(nil), initBytes...), serverInit...), other, rs, pskPayload(lt, pskCategoryLongTerm))
	hs, _ := json.Marshal(sendspinMessage{Type: "noise/handshake", Payload: mustJSON(map[string]string{"data": base64.RawURLEncoding.EncodeToString(msg1)})})
	c.send(t, true, wsText, hs)
	var one [1]byte
	if _, err := c.br.Read(one[:]); err == nil {
		t.Error("the key of another server must fail the handshake")
	}
}

func TestPairingIsRefusedOnAnUnpairedSession(t *testing.T) {
	_, srv := newTestPlayer(t, 40, false)
	f := connectFakeServer(t, srv) // Sentinel PSK
	f.sendEncrypted("server/hello", map[string]any{"name": "Music Assistant"})
	f.expect("client/hello")
	f.sendEncrypted("server/activate", map[string]any{
		"activities": []string{"pairing"}, "active_roles": []string{}, "pairing": map[string]string{"method": "pairing_psk"},
	})
	abort := f.expect("pair/abort")
	if abort["reason"] != "method_not_supported" || abort["pairing_index"] != float64(1) {
		t.Errorf("pair/abort = %v", abort)
	}
}

func TestPlaybackWithoutPairingNeedsUnpairedAccess(t *testing.T) {
	_, srv := newTestPlayer(t, 40, false)
	f := connectFakeServer(t, srv)
	f.sendEncrypted("server/hello", map[string]any{"name": "Music Assistant"})
	hello := f.expect("client/hello")
	if hello["unpaired_access"].(map[string]any)["enabled"] != false {
		t.Errorf("unpaired_access = %v", hello["unpaired_access"])
	}
	f.sendEncrypted("server/activate", map[string]any{"activities": []string{"playback"}, "active_roles": []string{"player@v1"}})
	if bye := f.expect("client/goodbye"); bye["reason"] != "pairing_required" {
		t.Errorf("goodbye = %v, want pairing_required", bye)
	}
}

func TestActivationOfAnUnknownRoleIsUnauthorized(t *testing.T) {
	_, srv := newTestPlayer(t, 40, true)
	f := connectFakeServer(t, srv)
	f.sendEncrypted("server/hello", map[string]any{"name": "Music Assistant"})
	f.expect("client/hello")
	f.sendEncrypted("server/activate", map[string]any{"activities": []string{"playback"}, "active_roles": []string{"source@v1"}})
	if bye := f.expect("client/goodbye"); bye["reason"] != "unauthorized" {
		t.Errorf("goodbye = %v, want unauthorized", bye)
	}
}

func TestPairedSessionMayNotPair(t *testing.T) {
	p, srv := newTestPlayer(t, 40, false)
	f, _ := pairViaToken(t, p, srv, nil)
	f.sendEncrypted("server/activate", map[string]any{"activities": []string{"pairing"}, "active_roles": []string{}, "pairing": map[string]string{"method": "pairing_psk"}})
	if bye := f.expect("client/goodbye"); bye["reason"] != "unauthorized" {
		t.Errorf("goodbye = %v", bye)
	}
}

func TestUnpairForgetsTheRecord(t *testing.T) {
	p, srv := newTestPlayer(t, 40, false)
	f, lt := pairViaToken(t, p, srv, nil)
	f.sendEncrypted("server/unpair", map[string]any{})
	if bye := f.expect("client/goodbye"); bye["reason"] != "unpaired" {
		t.Errorf("goodbye = %v", bye)
	}
	if _, _, ok := p.store.Match(pskCategoryLongTerm, pskID(lt)); ok {
		t.Error("the record must be gone after server/unpair")
	}
	f.expectClosed()
}

func TestAbortKeepsNoRecord(t *testing.T) {
	p, srv := newTestPlayer(t, 40, false)
	_, pairingPSK, err := parsePairingToken(pairingToken(p.identity.PublicKey().Bytes(), p.store.PairingPSK()))
	mustNoise(t, err)
	f := connectFakeServer(t, srv)
	f.sendEncrypted("server/hello", map[string]any{"name": "Music Assistant"})
	f.expect("client/hello")
	f.rehandshake(pairingPSK, pskCategoryPairing)
	f.sendEncrypted("server/activate", map[string]any{"activities": []string{"pairing"}, "active_roles": []string{}, "pairing": map[string]string{"method": "pairing_psk"}})
	f.expect("client/pair-init")
	f.expect("client/pair-finalize")
	f.sendEncrypted("pair/abort", map[string]string{"reason": "user_cancelled"})
	f.sendEncrypted("server/pair-finalize", map[string]any{}) // a late confirmation after the abort
	f.sendEncrypted("server/activate", map[string]any{"activities": []string{}, "active_roles": []string{}})
	_ = f.c.conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	var one [1]byte
	if n, err := f.c.br.Read(one[:]); err == nil {
		t.Errorf("the player sent %d bytes after an abort and a late confirmation", n)
	}
	if p.store.RecordCount() != 0 {
		t.Error("an aborted pairing must not leave a record")
	}
}

// serverNow is the server's clock now, as the player sees it.
func (f *fakeServer) serverNow() int64 {
	return f.clientClock + time.Since(f.clockAt).Microseconds() + f.offset
}

func (f *fakeServer) sendBinary(plain []byte) {
	f.t.Helper()
	ct, err := f.send.Encrypt(nil, plain)
	mustNoise(f.t, err)
	f.c.send(f.t, true, wsBinary, ct)
}

func sendspinAudioMessage(ts int64, data []byte) []byte {
	b := []byte{binaryPlayerAudio}
	b = binary.BigEndian.AppendUint64(b, uint64(ts))
	b = binary.BigEndian.AppendUint32(b, 0)
	return append(b, data...)
}

func streamStartPayload(codec string, rate int) map[string]any {
	return map[string]any{
		"server_transmitted": 0,
		"player":             map[string]any{"codec": codec, "sample_rate": rate, "channels": 2, "bit_depth": 16},
	}
}

// joinForPlayback does everything up to the first client/state.
func joinForPlayback(t *testing.T, srv *httptest.Server, activities []string) *fakeServer {
	t.Helper()
	f := connectFakeServer(t, srv)
	f.sendEncrypted("server/hello", map[string]any{"name": "Music Assistant"})
	f.expect("client/hello")
	f.sendEncrypted("server/activate", map[string]any{"activities": activities, "active_roles": []string{"player@v1"}})
	f.answerBurst(1_000_000)
	f.expect("client/state")
	return f
}

func TestAudioOfAStreamIsPlayed(t *testing.T) {
	_, srv, out := newTestPlayerWithOutput(t, 40, true)
	f := joinForPlayback(t, srv, []string{"playback"})
	f.sendEncrypted("stream/start", streamStartPayload("pcm", 48000))

	ts := f.serverNow() + 150_000
	a, b, c := frames(0, frames20ms), frames(frames20ms, frames20ms), frames(2*frames20ms, frames20ms)
	f.sendBinary(sendspinAudioMessage(ts, a))
	f.sendBinary(sendspinAudioMessage(ts+20_000, b))
	f.sendBinary(sendspinAudioMessage(ts+40_000, c))
	waitFor(t, "the audio on the output", func() bool { return endsWith(out, a, append(append([]byte(nil), b...), c...)) })
	if got := out.last().format; got != stereo48 {
		t.Errorf("output format = %+v", got)
	}
}

func TestAudioWithoutThePlaybackActivityIsDiscarded(t *testing.T) {
	_, srv, out := newTestPlayerWithOutput(t, 40, true)
	f := joinForPlayback(t, srv, []string{}) // the role is active, the activity is not
	f.sendEncrypted("stream/start", streamStartPayload("pcm", 48000))
	f.sendBinary(sendspinAudioMessage(f.serverNow()+100_000, frames(0, frames20ms)))
	time.Sleep(300 * time.Millisecond)
	if out.last() != nil {
		t.Error("audio without playback must not be played")
	}
}

func TestStreamEndStopsTheOutputAndLaterAudioIsDiscarded(t *testing.T) {
	_, srv, out := newTestPlayerWithOutput(t, 40, true)
	f := joinForPlayback(t, srv, []string{"playback"})
	f.sendEncrypted("stream/start", streamStartPayload("pcm", 48000))
	f.sendBinary(sendspinAudioMessage(f.serverNow()+100_000, frames(0, frames20ms)))
	waitFor(t, "the output", func() bool { return out.last() != nil && len(out.last().written()) > 0 })
	first := out.last()
	f.sendEncrypted("stream/end", map[string]any{})
	waitFor(t, "the output to close", first.isClosed)
	f.sendBinary(sendspinAudioMessage(f.serverNow()+100_000, frames(0, frames20ms)))
	time.Sleep(300 * time.Millisecond)
	if len(out.all()) != 1 {
		t.Errorf("%d outputs, want audio after stream/end to be discarded", len(out.all()))
	}
}

func TestStreamClearRestartsTheOutput(t *testing.T) {
	_, srv, out := newTestPlayerWithOutput(t, 40, true)
	f := joinForPlayback(t, srv, []string{"playback"})
	f.sendEncrypted("stream/start", streamStartPayload("pcm", 48000))
	f.sendBinary(sendspinAudioMessage(f.serverNow()+100_000, frames(0, frames20ms)))
	waitFor(t, "the output", func() bool { return out.last() != nil && len(out.last().written()) > 0 })
	first := out.last()
	f.sendEncrypted("stream/clear", map[string]any{"roles": []string{"player"}}) // a seek
	waitFor(t, "the output to close", first.isClosed)
	f.sendBinary(sendspinAudioMessage(f.serverNow()+100_000, frames(500, frames20ms)))
	waitFor(t, "a new output", func() bool { return len(out.all()) == 2 && len(out.last().written()) > 0 })
}

func TestStreamClearOfAnotherRoleKeepsTheOutput(t *testing.T) {
	_, srv, out := newTestPlayerWithOutput(t, 40, true)
	f := joinForPlayback(t, srv, []string{"playback"})
	f.sendEncrypted("stream/start", streamStartPayload("pcm", 48000))
	f.sendBinary(sendspinAudioMessage(f.serverNow()+100_000, frames(0, frames20ms)))
	waitFor(t, "the output", func() bool { return out.last() != nil && len(out.last().written()) > 0 })
	f.sendEncrypted("stream/clear", map[string]any{"roles": []string{"visualizer"}})
	time.Sleep(150 * time.Millisecond)
	if out.last().isClosed() {
		t.Error("clearing another role must not stop the player")
	}
}

func TestAFormatThePlayerDidNotOfferClosesTheConnection(t *testing.T) {
	_, srv, _ := newTestPlayerWithOutput(t, 40, true)
	f := joinForPlayback(t, srv, []string{"playback"})
	f.sendEncrypted("stream/start", streamStartPayload("flac", 48000))
	f.expectClosed()
}

func TestATooShortAudioChunkClosesTheConnection(t *testing.T) {
	_, srv, _ := newTestPlayerWithOutput(t, 40, true)
	f := joinForPlayback(t, srv, []string{"playback"})
	f.sendEncrypted("stream/start", streamStartPayload("pcm", 48000))
	f.sendBinary([]byte{binaryPlayerAudio, 1, 2, 3, 4})
	f.expectClosed()
}

func playerCommand(command string, fields map[string]any) map[string]any {
	p := map[string]any{"command": command}
	for k, v := range fields {
		p[k] = v
	}
	return map[string]any{"player": p}
}

func devicePlatform(p *sendspinPlayer) *fakePlatform { return p.plat.(*fakePlatform) }

func TestVolumeCommandSetsTheDeviceVolumeAndIsReported(t *testing.T) {
	p, srv, _ := newTestPlayerWithOutput(t, 40, true)
	f := joinForPlayback(t, srv, []string{"playback"})
	f.sendEncrypted("server/command", playerCommand("volume", map[string]any{"volume": 70}))
	state := f.expect("client/state")
	if got := state["player"].(map[string]any)["volume"]; got != float64(70) {
		t.Errorf("reported volume = %v, want 70", got)
	}
	if calls := devicePlatform(p).volumeSet; len(calls) != 1 || calls[0] != 70 {
		t.Errorf("device volume calls = %v, want [70]", calls)
	}
	f.sendEncrypted("server/command", playerCommand("volume", map[string]any{"volume": 250})) // out of range
	f.expect("client/state")
	if calls := devicePlatform(p).volumeSet; calls[len(calls)-1] != 100 {
		t.Errorf("a volume above 100 must be limited, got %v", calls)
	}
}

func TestMuteCommandMutesTheMusicAndOutlivesTheConnection(t *testing.T) {
	p, srv, _ := newTestPlayerWithOutput(t, 40, true)
	f := joinForPlayback(t, srv, []string{"playback"})
	f.sendEncrypted("server/command", playerCommand("mute", map[string]any{"mute": true}))
	state := f.expect("client/state")
	if state["player"].(map[string]any)["muted"] != true {
		t.Errorf("player state = %v, want muted", state["player"])
	}
	if s := p.activeSessions()[0]; !s.audio.Muted() {
		t.Error("the audio player must be muted")
	}
	f.c.conn.Close()

	// the next connection starts muted: the mute is the player's, not the connection's
	f2 := joinForPlayback(t, srv, []string{"playback"})
	_ = f2
	waitFor(t, "the new session", func() bool {
		for _, s := range p.activeSessions() {
			if s != nil && s.audio != nil && s.audio.Muted() {
				return true
			}
		}
		return false
	})
}

func TestOutputDelayIsOnlyForPairedServers(t *testing.T) {
	// an unpaired session does not offer it, and ignores the command
	p, srv, _ := newTestPlayerWithOutput(t, 40, true)
	f := connectFakeServer(t, srv)
	f.sendEncrypted("server/hello", map[string]any{"name": "Music Assistant"})
	f.expect("client/hello")
	f.sendEncrypted("server/activate", map[string]any{"activities": []string{"playback"}, "active_roles": []string{"player@v1"}})
	f.answerBurst(1_000_000)
	state := f.expect("client/state")
	if cmds := state["player"].(map[string]any)["supported_commands"].([]any); len(cmds) != 2 {
		t.Errorf("unpaired session offers %v, want volume and mute", cmds)
	}
	f.sendEncrypted("server/command", playerCommand("set_output_delay", map[string]any{"output_delay_ms": 300}))
	time.Sleep(150 * time.Millisecond)
	if p.store.OutputDelayMS() != 0 {
		t.Error("an unpaired session must not set the output delay")
	}

	// a paired one does, keeps the value, and applies it
	p2, srv2, _ := newTestPlayerWithOutput(t, 40, false)
	f2, _ := pairViaToken(t, p2, srv2, nil)
	f2.sendEncrypted("server/activate", map[string]any{"activities": []string{"playback"}, "active_roles": []string{"player@v1"}})
	f2.answerBurst(1_000_000)
	state = f2.expect("client/state")
	cmds := state["player"].(map[string]any)["supported_commands"].([]any)
	if len(cmds) != 3 || cmds[2] != "set_output_delay" {
		t.Errorf("paired session offers %v, want set_output_delay too", cmds)
	}
	f2.sendEncrypted("server/command", playerCommand("set_output_delay", map[string]any{"output_delay_ms": 250}))
	state = f2.expect("client/state")
	if state["player"].(map[string]any)["output_delay_ms"] != float64(250) {
		t.Errorf("state = %v", state["player"])
	}
	if p2.store.OutputDelayMS() != 250 {
		t.Errorf("stored delay = %d, want 250", p2.store.OutputDelayMS())
	}
	if d := p2.activeSessions()[0].audio.outputDelay(); d != 250_000 {
		t.Errorf("the audio player's delay = %d µs, want 250000", d)
	}
}

func TestVolumeChangedOnTheDeviceIsReported(t *testing.T) {
	p, srv, _ := newTestPlayerWithOutput(t, 40, true)
	f := joinForPlayback(t, srv, []string{"playback"})
	devicePlatform(p).mu.Lock()
	devicePlatform(p).volume = 55 // the ring was turned
	devicePlatform(p).mu.Unlock()
	p.volumeChanged(55)
	state := f.expect("client/state")
	if state["player"].(map[string]any)["volume"] != float64(55) {
		t.Errorf("state = %v, want volume 55", state["player"])
	}
}

func TestACommandThePlayerDoesNotOfferIsIgnored(t *testing.T) {
	p, srv, _ := newTestPlayerWithOutput(t, 40, true)
	f := joinForPlayback(t, srv, []string{"playback"})
	f.sendEncrypted("server/command", playerCommand("set_multichannel_group", map[string]any{}))
	f.sendEncrypted("server/command", playerCommand("volume", map[string]any{"volume": 20}))
	state := f.expect("client/state") // only the volume command answers
	if state["player"].(map[string]any)["volume"] != float64(20) {
		t.Errorf("state = %v", state["player"])
	}
	if calls := devicePlatform(p).volumeSet; len(calls) != 1 {
		t.Errorf("volume calls = %v", calls)
	}
}

func TestMusicLevelReachesTheAudioAndStaysForNewConnections(t *testing.T) {
	p, srv, _ := newTestPlayerWithOutput(t, 40, true)
	f := joinForPlayback(t, srv, []string{"playback"})
	p.SetMusicLevel(0.25)
	waitFor(t, "the level", func() bool {
		s := p.activeSessions()[0]
		s.audio.mu.Lock()
		defer s.audio.mu.Unlock()
		return s.audio.duck == 0.25
	})
	f.c.conn.Close()
	f2 := joinForPlayback(t, srv, []string{"playback"})
	_ = f2
	waitFor(t, "the new connection to start at that level", func() bool {
		for _, s := range p.activeSessions() {
			if s.audio != nil {
				s.audio.mu.Lock()
				d := s.audio.duck
				s.audio.mu.Unlock()
				if d == 0.25 {
					return true
				}
			}
		}
		return false
	})
}
