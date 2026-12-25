package main

import (
	"crypto/ecdh"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// fakeServer plays Music Assistant's side of a Sendspin connection: it is
// the Noise initiator and speaks the encrypted messages.
type fakeServer struct {
	t    *testing.T
	c    *wsTestClient
	s    *ecdh.PrivateKey
	send *noiseCipher // server to client
	recv *noiseCipher // client to server
}

func newTestPlayer(t *testing.T, volume int) (*sendspinPlayer, *httptest.Server) {
	t.Helper()
	identity, err := loadIdentity(t.TempDir() + "/key")
	if err != nil {
		t.Fatal(err)
	}
	cfg := deviceConfig{friendlyName: "Echo Test", macAddress: "AA:BB:CC:DD:EE:FF", model: "Echo", serverInfo: "echosat test"}
	p := &sendspinPlayer{log: log.New(io.Discard, "", 0), identity: identity, cfg: cfg, plat: &fakePlatform{volume: volume}}
	mux := http.NewServeMux()
	mux.HandleFunc(sendspinPath, p.handle)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return p, srv
}

func (f *fakeServer) sendText(msgType string, payload any) []byte {
	f.t.Helper()
	b, err := json.Marshal(sendspinMessage{Type: msgType, Payload: mustJSON(payload)})
	if err != nil {
		f.t.Fatal(err)
	}
	f.c.send(f.t, true, wsText, b)
	return b
}

// connect does the handshake as the initiator, with the Sentinel PSK.
func connectFakeServer(t *testing.T, srv *httptest.Server) *fakeServer {
	t.Helper()
	c, _ := dialWS(t, srv, "")
	f := &fakeServer{t: t, c: c}
	var err error
	f.s, err = newEphemeralKey()
	if err != nil {
		t.Fatal(err)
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
	if err != nil {
		t.Fatal(err)
	}
	rs, err := ecdh.X25519().NewPublicKey(clientPub)
	if err != nil {
		t.Fatal(err)
	}

	serverInit := f.sendText("server/init", map[string]any{
		"server_id": base64.RawURLEncoding.EncodeToString(f.s.PublicKey().Bytes()),
		"version":   1,
	})
	prologue := append(append([]byte(nil), initBytes...), serverInit...)

	// Noise message 1 as the initiator: e, es, ss
	ss := newSymmetricState()
	ss.mixHash(prologue)
	ss.mixHash(f.s.PublicKey().Bytes())
	ss.mixHash(rs.Bytes())
	e, err := newEphemeralKey()
	if err != nil {
		t.Fatal(err)
	}
	ss.mixHash(e.PublicKey().Bytes())
	mustNoise(t, ss.mixKey(e.PublicKey().Bytes()))
	es, err := e.ECDH(rs)
	mustNoise(t, err)
	mustNoise(t, ss.mixKey(es))
	sse, err := f.s.ECDH(rs)
	mustNoise(t, err)
	mustNoise(t, ss.mixKey(sse))
	payload := mustJSON(map[string]string{"psk_id": pskID(sentinelPSK()), "psk_category": "sn"})
	ct, err := ss.encryptAndHash(payload)
	mustNoise(t, err)
	msg1 := append(e.PublicKey().Bytes(), ct...)
	f.sendText("noise/handshake", map[string]string{"data": base64.RawURLEncoding.EncodeToString(msg1)})

	// Noise message 2: e, ee, se, psk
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
	re, err := ecdh.X25519().NewPublicKey(msg2[:32])
	mustNoise(t, err)
	ss.mixHash(msg2[:32])
	mustNoise(t, ss.mixKey(msg2[:32]))
	ee, err := e.ECDH(re)
	mustNoise(t, err)
	mustNoise(t, ss.mixKey(ee))
	se, err := f.s.ECDH(re)
	mustNoise(t, err)
	mustNoise(t, ss.mixKey(se))
	mustNoise(t, ss.mixKeyAndHash(sentinelPSK()))
	pt, err := ss.decryptAndHash(msg2[32:])
	mustNoise(t, err)
	if string(pt) != "{}" {
		t.Fatalf("payload 2 = %q", pt)
	}
	keys := hkdf(ss.ck, nil, 2)
	f.send, err = newNoiseCipher(keys[0][:])
	mustNoise(t, err)
	f.recv, err = newNoiseCipher(keys[1][:])
	mustNoise(t, err)
	return f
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
		f.sendEncrypted("server/time", map[string]int64{
			"client_transmitted": t1, "server_received": t1 + offset + 300, "server_transmitted": t1 + offset + 310,
		})
	}
}

func TestPlayerJoinsAndReportsItsState(t *testing.T) {
	_, srv := newTestPlayer(t, 40)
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
	_, srv := newTestPlayer(t, 40)
	f := connectFakeServer(t, srv)
	f.sendEncrypted("server/hello", map[string]any{"name": "Music Assistant"})
	f.expect("client/hello")
	f.sendEncrypted("server/activate", map[string]any{"activities": []string{}, "active_roles": []string{}})
	f.answerBurst(500)
	_ = f.c.conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	var one [1]byte
	if n, err := f.c.br.Read(one[:]); err == nil {
		t.Errorf("the player sent %d bytes although no role is active", n)
	}
}

func TestServerErrorEndsTheConnection(t *testing.T) {
	_, srv := newTestPlayer(t, 40)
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
	_, srv := newTestPlayer(t, 40)
	c, _ := dialWS(t, srv, "")
	_, initBytes := c.receive(t)
	_ = initBytes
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
