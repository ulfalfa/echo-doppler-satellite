package main

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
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
	cfg      deviceConfig
	plat     platform
	store    *sendspinStore
	// unpairedAccess lets a server that is not paired use the player, once the
	// operator has approved it there. Without it a server has to pair first.
	unpairedAccess bool
	// openSink starts the audio output; outputLeadUS is how long the sound
	// takes from being written to being heard.
	openSink     sinkOpener
	outputLeadUS int64

	mu       sync.Mutex
	sessions map[*sendspinSession]struct{}
	muted    bool    // the player's mute, which outlives a connection
	quiet    float64 // how much the music is turned down for speech: 0 not, 1 fully
}

func (p *sendspinPlayer) addSession(s *sendspinSession) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sessions == nil {
		p.sessions = map[*sendspinSession]struct{}{}
	}
	p.sessions[s] = struct{}{}
}

func (p *sendspinPlayer) removeSession(s *sendspinSession) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.sessions, s)
}

func (p *sendspinPlayer) activeSessions() []*sendspinSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*sendspinSession, 0, len(p.sessions))
	for s := range p.sessions {
		out = append(out, s)
	}
	return out
}

// volumeChanged tells every server about a new device volume, whether the ring,
// Home Assistant or a server made it.
func (p *sendspinPlayer) volumeChanged(int) {
	for _, s := range p.activeSessions() {
		if err := s.sendPlayerState(); err != nil {
			p.log.Printf("sendspin: %v", err)
		}
	}
}

// setMuted mutes or unmutes the music for all connections.
func (p *sendspinPlayer) setMuted(muted bool) {
	p.mu.Lock()
	p.muted = muted
	p.mu.Unlock()
	for _, s := range p.activeSessions() {
		if s.audio != nil {
			s.audio.SetMuted(muted)
		}
	}
}

func (p *sendspinPlayer) isMuted() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.muted
}

// SetMusicLevel turns the music down (level 0 is silent, 1 is full) while the
// device speaks.
func (p *sendspinPlayer) SetMusicLevel(level float64) {
	p.mu.Lock()
	p.quiet = 1 - min(1, max(0, level))
	p.mu.Unlock()
	for _, s := range p.activeSessions() {
		if s.audio != nil {
			s.audio.SetDuck(level)
		}
	}
}

func (p *sendspinPlayer) musicLevel() float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return 1 - p.quiet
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

const (
	binaryJSON        = 0 // type of a binary message that carries a JSON message
	binaryPlayerAudio = 4 // type of an audio chunk for the player role

	timeBurstSize     = 8               // time requests per burst, as the specification demands at least
	timeBurstInterval = 5 * time.Second // bursts must start at most 10 s apart
	timeReplyTimeout  = 2 * time.Second
	idleTimeout       = 90 * time.Second
	handshakeTimeout  = 30 * time.Second

	// required_lead_time_ms is at least the audio the output path holds:
	// the sink of the Echo alone takes about 630 ms.
	playerLeadTimeMS  = 1500
	playerMinBufferMS = 500
	playerBufferBytes = 1 << 20

	playerRole = "player@v1"
)

var (
	errSendspinHandshake = errors.New("sendspin handshake failed")
	errSessionEnded      = errors.New("session ended")
)

func (p *sendspinPlayer) handle(w http.ResponseWriter, r *http.Request) {
	ws, err := upgradeWebSocket(w, r)
	if err != nil {
		p.log.Printf("sendspin: %s: %v", r.RemoteAddr, err)
		return
	}
	defer ws.conn.Close()
	p.log.Printf("sendspin: connection from %s", ws.RemoteAddr())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &sendspinSession{p: p, ws: ws, ctx: ctx, start: time.Now(), filter: newTimeFilter(), timeReplies: make(chan timeReply, 4)}
	p.addSession(s)
	defer p.removeSession(s)
	if err := s.handshake(); err != nil {
		p.log.Printf("sendspin: %v", err)
		return
	}
	p.log.Printf("sendspin: encrypted channel to %s established (%s)", s.serverID, categoryName(s.matched))
	if err := s.run(); err != nil && !errors.Is(err, errSessionEnded) {
		p.log.Printf("sendspin: connection ended: %v", err)
	}
}

func categoryName(c string) string {
	switch c {
	case pskCategoryPairing:
		return "pairing key"
	case pskCategoryLongTerm:
		return "paired"
	}
	return "unpaired"
}

// sendspinSession is one connection of Music Assistant to the player.
type sendspinSession struct {
	p     *sendspinPlayer
	ws    *wsConn
	ctx   context.Context
	start time.Time

	serverID string
	rs       *ecdh.PublicKey // the server's static key
	send     *noiseCipher
	recv     *noiseCipher
	smu      sync.Mutex // keeps the order of the nonces the order of the writes

	// what the current Noise session was built on
	matched      string // category of the PSK: pairing, long-term or sentinel
	matchedPSK   []byte
	lastHash     []byte // handshake hash: the prologue of a re-handshake
	pairingIndex int    // pairing activations since the last handshake
	pendingLT    []byte // the long-term PSK offered in client/pair-finalize

	timeReplies chan timeReply

	mu          sync.Mutex
	filter      *timeFilter
	activated   bool
	playerRole  bool
	playback    bool // 'playback' is among the activities
	stateSent   bool
	syncStarted bool

	audio        *pcmPlayer
	streamActive bool
	format       pcmFormat
	lastVolume   int // the volume the server was told last
}

type timeReply struct {
	clientTransmitted, serverReceived, serverTransmitted, received int64
}

// micros is our clock for the time filter: microseconds since the connection began.
func (s *sendspinSession) micros() int64 { return time.Since(s.start).Microseconds() }

func (s *sendspinSession) readText(what string) (sendspinMessage, []byte, error) {
	_ = s.ws.conn.SetReadDeadline(time.Now().Add(handshakeTimeout))
	op, data, err := s.ws.ReadMessage()
	if err != nil {
		return sendspinMessage{}, nil, fmt.Errorf("%w: waiting for %s: %v", errSendspinHandshake, what, err)
	}
	if op != wsText {
		return sendspinMessage{}, nil, fmt.Errorf("%w: %s arrived as a binary message", errSendspinHandshake, what)
	}
	var msg sendspinMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		return sendspinMessage{}, nil, fmt.Errorf("%w: %s is not JSON: %v", errSendspinHandshake, what, err)
	}
	return msg, data, nil
}

// noiseResult is what answering a first Noise message produces.
type noiseResult struct {
	msg2     []byte
	send     *noiseCipher
	recv     *noiseCipher
	hash     []byte
	category string
	psk      []byte
}

// negotiate answers the first Noise message of a handshake or re-handshake:
// it picks the PSK the server refers to, or the Sentinel if we hold none.
func (s *sendspinSession) negotiate(prologue, msg1 []byte) (noiseResult, error) {
	r := newNoiseResponder(prologue, s.p.identity, s.rs, newEphemeralKey)
	payload, err := r.ReadMessage1(msg1)
	if err != nil {
		return noiseResult{}, fmt.Errorf("%w: %v", errSendspinHandshake, err)
	}
	var pre struct {
		PSKID       string `json:"psk_id"`
		PSKCategory string `json:"psk_category"`
	}
	if err := json.Unmarshal(payload, &pre); err != nil {
		return noiseResult{}, fmt.Errorf("%w: the first Noise payload is not JSON: %v", errSendspinHandshake, err)
	}
	category, psk := pskCategorySentinel, sentinelPSK()
	if p, server, ok := s.p.store.Match(pre.PSKCategory, pre.PSKID); ok {
		if pre.PSKCategory == pskCategoryLongTerm && server != s.serverID {
			return noiseResult{}, fmt.Errorf("%w: the key belongs to another server", errSendspinHandshake)
		}
		category, psk = pre.PSKCategory, p
	} else if pre.PSKID != pskID(sentinelPSK()) {
		// a key we do not hold (for example after a reset): the server may offer pairing again
		s.p.log.Printf("sendspin: the server refers to a %q key we do not hold: continuing unpaired", pre.PSKCategory)
	}
	msg2, send, recv, err := r.WriteMessage2(psk, []byte("{}"))
	if err != nil {
		return noiseResult{}, fmt.Errorf("%w: %v", errSendspinHandshake, err)
	}
	return noiseResult{msg2: msg2, send: send, recv: recv, hash: r.Hash(), category: category, psk: psk}, nil
}

func noiseHandshakeMessage(msg2 []byte) ([]byte, error) {
	return json.Marshal(sendspinMessage{Type: "noise/handshake", Payload: mustJSON(map[string]string{
		"data": base64.RawURLEncoding.EncodeToString(msg2),
	})})
}

// handshake runs client/init, server/init and the two Noise messages.
func (s *sendspinSession) handshake() error {
	initBytes, err := json.Marshal(sendspinMessage{Type: "client/init", Payload: mustJSON(map[string]any{
		"client_id": clientID(s.p.identity),
		"version":   sendspinVersion,
		"suite":     suiteAESGCM,
	})})
	if err != nil {
		return fmt.Errorf("encode client/init: %w", err)
	}
	if err := s.ws.WriteMessage(wsText, initBytes); err != nil {
		return err
	}

	msg, serverInitBytes, err := s.readText("server/init")
	if err != nil {
		return err
	}
	if msg.Type == "server/error" {
		return fmt.Errorf("%w: the server refused client/init: %s", errSendspinHandshake, truncate(string(msg.Payload), 200))
	}
	var si struct {
		ServerID string `json:"server_id"`
		Version  int    `json:"version"`
	}
	if msg.Type != "server/init" || json.Unmarshal(msg.Payload, &si) != nil || si.Version != sendspinVersion {
		return fmt.Errorf("%w: unexpected first message %s", errSendspinHandshake, truncate(string(serverInitBytes), 200))
	}
	rsBytes, err := base64.RawURLEncoding.DecodeString(si.ServerID)
	if err != nil {
		return fmt.Errorf("%w: server_id is not base64url: %v", errSendspinHandshake, err)
	}
	if s.rs, err = ecdh.X25519().NewPublicKey(rsBytes); err != nil {
		return fmt.Errorf("%w: server_id is not a Curve25519 key: %v", errSendspinHandshake, err)
	}
	s.serverID = si.ServerID

	hs, _, err := s.readText("the first Noise message")
	if err != nil {
		return err
	}
	var noise struct {
		Data string `json:"data"`
	}
	if hs.Type != "noise/handshake" || json.Unmarshal(hs.Payload, &noise) != nil {
		return fmt.Errorf("%w: expected noise/handshake, got %s", errSendspinHandshake, hs.Type)
	}
	msg1, err := base64.RawURLEncoding.DecodeString(noise.Data)
	if err != nil {
		return fmt.Errorf("%w: noise data is not base64url: %v", errSendspinHandshake, err)
	}

	res, err := s.negotiate(append(append([]byte(nil), initBytes...), serverInitBytes...), msg1)
	if err != nil {
		return err
	}
	reply, err := noiseHandshakeMessage(res.msg2)
	if err != nil {
		return fmt.Errorf("encode the second Noise message: %w", err)
	}
	if err := s.ws.WriteMessage(wsText, reply); err != nil {
		return err
	}
	s.adopt(res)
	return nil
}

// adopt switches to the keys and facts of a finished handshake. The receiving
// side only changes in the reading goroutine; the sending side is set by the
// caller under smu for a re-handshake.
func (s *sendspinSession) adopt(res noiseResult) {
	s.send, s.recv = res.send, res.recv
	s.matched, s.matchedPSK, s.lastHash = res.category, res.psk, res.hash
	s.pairingIndex = 0
	s.pendingLT = nil
}

// sendJSON sends an encrypted JSON message.
func (s *sendspinSession) sendJSON(msgType string, payload any) error {
	return s.sendJSONThen(msgType, payload, nil)
}

// sendJSONThen sends a message and then, under the same lock, switches the
// sending cipher: nothing is sent with the old key after the message, and
// nothing with the new key before it.
func (s *sendspinSession) sendJSONThen(msgType string, payload any, next *noiseCipher) error {
	body, err := json.Marshal(sendspinMessage{Type: msgType, Payload: mustJSON(payload)})
	if err != nil {
		return fmt.Errorf("encode %s: %w", msgType, err)
	}
	s.smu.Lock()
	defer s.smu.Unlock()
	ct, err := s.send.Encrypt(nil, append([]byte{binaryJSON}, body...))
	if err != nil {
		return err
	}
	if err := s.ws.WriteMessage(wsBinary, ct); err != nil {
		return err
	}
	if next != nil {
		s.send = next
	}
	return nil
}

// goodbye tells the server why the connection ends, and ends it.
func (s *sendspinSession) goodbye(reason string) error {
	s.p.log.Printf("sendspin: leaving the server: %s", reason)
	if err := s.sendJSON("client/goodbye", map[string]string{"reason": reason}); err != nil {
		return err
	}
	return errSessionEnded
}

// run reads encrypted messages until the connection ends.
func (s *sendspinSession) run() error {
	for {
		_ = s.ws.conn.SetReadDeadline(time.Now().Add(idleTimeout))
		op, data, err := s.ws.ReadMessage()
		if err != nil {
			return err
		}
		received := s.micros()
		if op != wsBinary {
			return errors.New("a text message after the handshake")
		}
		plain, err := s.recv.Decrypt(nil, data)
		if err != nil {
			return err
		}
		if len(plain) == 0 {
			return errors.New("an empty message")
		}
		if plain[0] == binaryPlayerAudio {
			if err := s.onAudio(plain); err != nil {
				return err
			}
			continue
		}
		if plain[0] != binaryJSON {
			s.p.log.Printf("sendspin: binary message type %d (%d bytes) ignored", plain[0], len(plain)-1)
			continue
		}
		var msg sendspinMessage
		if err := json.Unmarshal(plain[1:], &msg); err != nil {
			return fmt.Errorf("a message that is not JSON: %w", err)
		}
		if err := s.dispatch(msg, received); err != nil {
			return err
		}
	}
}

func (s *sendspinSession) dispatch(msg sendspinMessage, received int64) error {
	switch msg.Type {
	case "server/hello":
		s.p.log.Printf("sendspin: server/hello %s", truncate(string(msg.Payload), 300))
		return s.sendHello()
	case "server/activate":
		return s.onActivate(msg.Payload)
	case "noise/handshake":
		return s.onRehandshake(msg.Payload)
	case "server/pair-finalize":
		return s.onPairFinalize()
	case "pair/abort":
		s.p.log.Printf("sendspin: the server aborted the pairing: %s", truncate(string(msg.Payload), 200))
		s.pendingLT = nil
	case "server/unpair":
		return s.onUnpair()
	case "server/command":
		return s.onCommand(msg.Payload)
	case "stream/start":
		return s.onStreamStart(msg.Payload)
	case "stream/clear":
		return s.onStreamClear(msg.Payload)
	case "stream/end":
		return s.onStreamEnd(msg.Payload)
	case "server/time":
		var t struct {
			ClientTransmitted int64 `json:"client_transmitted"`
			ServerReceived    int64 `json:"server_received"`
			ServerTransmitted int64 `json:"server_transmitted"`
		}
		if err := json.Unmarshal(msg.Payload, &t); err != nil {
			return fmt.Errorf("server/time: %w", err)
		}
		select {
		case s.timeReplies <- timeReply{t.ClientTransmitted, t.ServerReceived, t.ServerTransmitted, received}:
		default:
		}
	default:
		s.p.log.Printf("sendspin: %s %s", msg.Type, truncate(string(msg.Payload), 300))
	}
	return nil
}

// onRehandshake answers a new first Noise message inside the open channel:
// the server uses it to move to the pairing PSK or to a new long-term PSK.
func (s *sendspinSession) onRehandshake(payload json.RawMessage) error {
	var d struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(payload, &d); err != nil {
		return fmt.Errorf("noise/handshake: %w", err)
	}
	msg1, err := base64.RawURLEncoding.DecodeString(d.Data)
	if err != nil {
		return fmt.Errorf("noise/handshake data: %w", err)
	}
	res, err := s.negotiate(s.lastHash, msg1)
	if err != nil {
		return err
	}
	// message two still travels under the old keys
	if err := s.sendJSONThen("noise/handshake", map[string]string{"data": base64.RawURLEncoding.EncodeToString(res.msg2)}, res.send); err != nil {
		return err
	}
	s.recv = res.recv
	s.matched, s.matchedPSK, s.lastHash = res.category, res.psk, res.hash
	s.pairingIndex = 0
	s.pendingLT = nil
	s.p.log.Printf("sendspin: new session keys (%s)", categoryName(s.matched))
	return nil
}

type playerFormat struct {
	Codec      string `json:"codec"`
	Channels   int    `json:"channels"`
	SampleRate int    `json:"sample_rate"`
	BitDepth   int    `json:"bit_depth"`
}

func (s *sendspinSession) sendHello() error {
	cfg := s.p.cfg
	return s.sendJSON("client/hello", map[string]any{
		"name": cfg.friendlyName,
		"device_info": map[string]string{
			"product_name":     cfg.model,
			"manufacturer":     "Amazon",
			"software_version": cfg.serverInfo,
			"mac_address":      strings.ToLower(cfg.macAddress),
		},
		"supported_roles": []string{playerRole},
		"player@v1_support": map[string]any{
			"supported_formats": supportedFormats,
			"buffer_capacity":   playerBufferBytes,
		},
		"supported_pair_methods": map[string]any{"pairing_psk": map[string]any{"locations": []string{"operator"}}},
		"unpaired_access":        map[string]any{"enabled": s.p.unpairedAccess},
	})
}

// activitiesAllowed says whether a server may declare these activities for
// the PSK the session was built on.
func activitiesAllowed(category string, activities []string, unpaired bool) bool {
	playback, pairing := false, false
	for _, a := range activities {
		switch a {
		case "playback":
			playback = true
		case "pairing":
			pairing = true
		default:
			return false
		}
	}
	if category == pskCategoryLongTerm {
		return !pairing
	}
	return !playback || unpaired
}

// rejectActivation picks the goodbye for an activation that is not allowed.
func (s *sendspinSession) rejectActivation(activities []string) error {
	if s.matched == pskCategorySentinel && !s.p.unpairedAccess && activitiesAllowed(s.matched, activities, true) {
		return s.goodbye("pairing_required")
	}
	return s.goodbye("unauthorized")
}

func (s *sendspinSession) onActivate(payload json.RawMessage) error {
	var a struct {
		Activities  []string  `json:"activities"`
		ActiveRoles *[]string `json:"active_roles"`
		Pairing     *struct {
			Method string `json:"method"`
		} `json:"pairing"`
	}
	if err := json.Unmarshal(payload, &a); err != nil {
		return fmt.Errorf("server/activate: %w", err)
	}
	s.p.log.Printf("sendspin: server/activate %s", truncate(string(payload), 300))
	if !activitiesAllowed(s.matched, a.Activities, s.p.unpairedAccess) {
		return s.rejectActivation(a.Activities)
	}
	var roles []string
	if a.ActiveRoles != nil {
		roles = *a.ActiveRoles
	}
	for _, r := range roles {
		if r != playerRole {
			return s.goodbye("unauthorized")
		}
	}
	if len(roles) > 0 && !activitiesAllowed(s.matched, append(append([]string(nil), a.Activities...), "playback"), s.p.unpairedAccess) {
		return s.rejectActivation(append(append([]string(nil), a.Activities...), "playback"))
	}
	if contains(a.Activities, "pairing") {
		if err := s.startPairing(a.Pairing != nil && a.Pairing.Method == "pairing_psk"); err != nil {
			return err
		}
	}

	s.mu.Lock()
	s.activated = true
	if a.ActiveRoles != nil {
		s.playerRole = contains(roles, playerRole)
	}
	wasPlayback := s.playback
	s.playback = contains(a.Activities, "playback")
	// the clock is needed once the player is active; before that (for example
	// while pairing) there is nothing to schedule
	startSync := s.playerRole && !s.syncStarted
	if startSync {
		s.syncStarted = true
	}
	stopAudio := wasPlayback && !s.playback
	s.mu.Unlock()
	if startSync {
		go s.syncLoop()
		s.startAudio()
	}
	if stopAudio {
		s.endStream()
	}
	return s.maybeSendState()
}

// startPairing answers an activation that asks for pairing with the pairing
// PSK: the client offers a new long-term PSK and sends it right away.
func (s *sendspinSession) startPairing(methodIsPairingPSK bool) error {
	s.pairingIndex++
	if !methodIsPairingPSK || s.matched != pskCategoryPairing {
		return s.sendJSON("pair/abort", map[string]any{"pairing_index": s.pairingIndex, "reason": "method_not_supported"})
	}
	psk := make([]byte, 32)
	if _, err := rand.Read(psk); err != nil {
		return fmt.Errorf("make the long-term PSK: %w", err)
	}
	s.pendingLT = psk
	s.p.log.Printf("sendspin: pairing with %s", s.serverID)
	if err := s.sendJSON("client/pair-init", map[string]any{"pairing_index": s.pairingIndex}); err != nil {
		return err
	}
	return s.sendJSON("client/pair-finalize", map[string]string{"long_term_psk": base64.RawURLEncoding.EncodeToString(psk)})
}

// onPairFinalize keeps the record once the server confirms that it has its own.
func (s *sendspinSession) onPairFinalize() error {
	if s.pendingLT == nil {
		s.p.log.Printf("sendspin: server/pair-finalize without a pairing in progress ignored")
		return nil
	}
	if err := s.p.store.AddRecord(s.serverID, s.pendingLT); err != nil {
		return fmt.Errorf("keep the pairing record: %w", err)
	}
	s.pendingLT = nil
	s.p.log.Printf("sendspin: paired with %s", s.serverID)
	return nil
}

// onUnpair forgets the pairing with this server.
func (s *sendspinSession) onUnpair() error {
	if s.matched != pskCategoryLongTerm {
		return nil // an unpaired session ignores it
	}
	if err := s.p.store.RemoveRecord(s.matchedPSK); err != nil {
		return fmt.Errorf("forget the pairing: %w", err)
	}
	return s.goodbye("unpaired")
}

// syncLoop keeps the clock filter fed with bursts of time requests.
func (s *sendspinSession) syncLoop() {
	for s.ctx.Err() == nil {
		if m, e, added, ok := s.burst(); ok {
			s.mu.Lock()
			s.filter.Update(m, e, added)
			count := s.filter.Count()
			s.mu.Unlock()
			if count == 1 {
				s.p.log.Printf("sendspin: clock measured, offset %d µs, at most %d µs off", m, e)
			}
			if err := s.maybeSendState(); err != nil {
				s.p.log.Printf("sendspin: %v", err)
				return
			}
		}
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(timeBurstInterval):
		}
	}
}

// burst sends timeBurstSize time requests, each after the reply to the
// previous one, and returns the measurement with the lowest error. A burst
// in which a reply is missing is not valid.
func (s *sendspinSession) burst() (measurement, maxError, timeAdded int64, ok bool) {
	best := int64(-1)
	for i := 0; i < timeBurstSize; i++ {
		t1 := s.micros()
		if err := s.sendJSON("client/time", map[string]int64{"client_transmitted": t1}); err != nil {
			return 0, 0, 0, false
		}
		reply, got := s.awaitTimeReply(t1)
		if !got {
			s.p.log.Printf("sendspin: no answer to time request %d of %d", i+1, timeBurstSize)
			return 0, 0, 0, false
		}
		m, e, added := measure(t1, reply.serverReceived, reply.serverTransmitted, reply.received)
		if e > 0 && (best < 0 || e < best) {
			best, measurement, maxError, timeAdded = e, m, e, added
		}
	}
	return measurement, maxError, timeAdded, best > 0
}

func (s *sendspinSession) awaitTimeReply(t1 int64) (timeReply, bool) {
	timeout := time.NewTimer(timeReplyTimeout)
	defer timeout.Stop()
	for {
		select {
		case r := <-s.timeReplies:
			if r.clientTransmitted == t1 {
				return r, true
			}
		case <-timeout.C:
			return timeReply{}, false
		case <-s.ctx.Done():
			return timeReply{}, false
		}
	}
}

// supportedCommands are the commands a server may send. Setting the output
// delay is for paired servers only.
func (s *sendspinSession) supportedCommands() []string {
	commands := []string{"volume", "mute"}
	if s.matched == pskCategoryLongTerm {
		commands = append(commands, "set_output_delay")
	}
	return commands
}

// playerState is the full state of the player object of client/state.
func (s *sendspinSession) playerState() map[string]any {
	player := map[string]any{
		"output_delay_ms":       s.p.store.OutputDelayMS(),
		"required_lead_time_ms": playerLeadTimeMS,
		"min_buffer_ms":         playerMinBufferMS,
		"supported_commands":    s.supportedCommands(),
		"muted":                 s.p.isMuted(),
	}
	if v, err := s.p.plat.Volume(); err == nil {
		player["volume"] = v
		s.lastVolume = v
	}
	return player
}

// sendPlayerState reports the player's state, once the first one went out.
func (s *sendspinSession) sendPlayerState() error {
	s.mu.Lock()
	sent := s.stateSent
	s.mu.Unlock()
	if !sent {
		return nil
	}
	return s.sendJSON("client/state", map[string]any{"available": true, "player": s.playerState()})
}

// maybeSendState sends the first client/state once the player role is active
// and the clock filter has a measurement: the specification requires both.
func (s *sendspinSession) maybeSendState() error {
	s.mu.Lock()
	ready := s.activated && s.playerRole && s.filter.Count() >= 1 && !s.stateSent
	if ready {
		s.stateSent = true
	}
	s.mu.Unlock()
	if !ready {
		return nil
	}
	s.p.log.Printf("sendspin: sending the first client/state")
	return s.sendJSON("client/state", map[string]any{"available": true, "player": s.playerState()})
}

// onCommand carries out a command of the server: volume, mute or the output delay.
func (s *sendspinSession) onCommand(payload json.RawMessage) error {
	var c struct {
		Player *struct {
			Command       string `json:"command"`
			Volume        *int   `json:"volume"`
			Mute          *bool  `json:"mute"`
			OutputDelayMS *int   `json:"output_delay_ms"`
		} `json:"player"`
	}
	if err := json.Unmarshal(payload, &c); err != nil {
		return fmt.Errorf("server/command: %w", err)
	}
	s.mu.Lock()
	sent := s.stateSent
	s.mu.Unlock()
	if c.Player == nil || !sent || !contains(s.supportedCommands(), c.Player.Command) {
		s.p.log.Printf("sendspin: command ignored: %s", truncate(string(payload), 200))
		return nil
	}
	cmd := c.Player
	switch {
	case cmd.Command == "volume" && cmd.Volume != nil:
		if err := s.p.plat.SetVolume(min(100, max(0, *cmd.Volume))); err != nil {
			s.p.log.Printf("sendspin: set the volume: %v", err)
		}
	case cmd.Command == "mute" && cmd.Mute != nil:
		s.p.setMuted(*cmd.Mute)
	case cmd.Command == "set_output_delay" && cmd.OutputDelayMS != nil:
		ms := min(5000, max(0, *cmd.OutputDelayMS))
		if err := s.p.store.SetOutputDelayMS(ms); err != nil {
			s.p.log.Printf("sendspin: keep the output delay: %v", err)
		}
		if s.audio != nil {
			s.audio.SetOutputDelay(int64(ms) * 1000)
		}
	default:
		return fmt.Errorf("server/command: %q without its value", cmd.Command)
	}
	return s.sendPlayerState()
}

// startAudio makes the audio player of the session and runs it until the
// session ends.
func (s *sendspinSession) startAudio() {
	s.audio = newPCMPlayer(s.p.log, s.p.openSink, s.micros, s.toLocal, s.p.outputLeadUS)
	s.audio.SetOutputDelay(int64(s.p.store.OutputDelayMS()) * 1000)
	s.audio.SetMuted(s.p.isMuted())
	s.audio.SetDuck(s.p.musicLevel())
	go s.audio.Run(s.ctx)
}

// toLocal converts a server timestamp to our clock with the time filter.
func (s *sendspinSession) toLocal(server int64) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.filter.ClientTime(server)
}

// supportedFormats are the formats the player lists in client/hello.
var supportedFormats = []playerFormat{
	{Codec: "pcm", Channels: 2, SampleRate: 48000, BitDepth: 16},
	{Codec: "pcm", Channels: 2, SampleRate: 44100, BitDepth: 16},
}

func rolesInclude(roles []string, role string) bool {
	return roles == nil || contains(roles, role)
}

func (s *sendspinSession) onStreamStart(payload json.RawMessage) error {
	var st struct {
		Player *playerFormat `json:"player"`
	}
	if err := json.Unmarshal(payload, &st); err != nil {
		return fmt.Errorf("stream/start: %w", err)
	}
	if st.Player == nil {
		return nil // a stream of another role
	}
	s.mu.Lock()
	playback := s.playback && s.playerRole
	s.mu.Unlock()
	if !playback {
		return nil // the player object is ignored without the playback activity
	}
	if !slices.Contains(supportedFormats, *st.Player) {
		return fmt.Errorf("stream/start with a format the player did not offer: %+v", *st.Player)
	}
	s.mu.Lock()
	s.format = pcmFormat{rate: st.Player.SampleRate, channels: st.Player.Channels, bits: st.Player.BitDepth}
	s.streamActive = true
	s.mu.Unlock()
	s.p.log.Printf("sendspin: stream starts, %d Hz, %d channels, %d bit", st.Player.SampleRate, st.Player.Channels, st.Player.BitDepth)
	return nil
}

func (s *sendspinSession) onStreamClear(payload json.RawMessage) error {
	var c struct {
		Roles         []string `json:"roles"`
		FromTimestamp *int64   `json:"from_timestamp"`
	}
	if err := json.Unmarshal(payload, &c); err != nil {
		return fmt.Errorf("stream/clear: %w", err)
	}
	if s.audio == nil || !rolesInclude(c.Roles, "player") {
		return nil
	}
	if c.FromTimestamp != nil {
		s.audio.ClearFrom(*c.FromTimestamp)
	} else {
		s.audio.Clear()
	}
	return nil
}

func (s *sendspinSession) onStreamEnd(payload json.RawMessage) error {
	var e struct {
		Roles []string `json:"roles"`
	}
	if err := json.Unmarshal(payload, &e); err != nil {
		return fmt.Errorf("stream/end: %w", err)
	}
	if rolesInclude(e.Roles, "player") {
		s.endStream()
	}
	return nil
}

// endStream stops the output and ignores audio until the next stream/start.
func (s *sendspinSession) endStream() {
	s.mu.Lock()
	s.streamActive = false
	s.mu.Unlock()
	if s.audio != nil {
		s.audio.Clear()
	}
	s.p.log.Printf("sendspin: stream ended")
}

// onAudio queues an audio chunk: type 4, the server time of its first frame
// (int64), the send-ahead (uint32) and the audio.
func (s *sendspinSession) onAudio(plain []byte) error {
	if len(plain) < 13 {
		return fmt.Errorf("an audio chunk of %d bytes is shorter than its header", len(plain))
	}
	s.mu.Lock()
	active, format := s.streamActive && s.playback, s.format
	s.mu.Unlock()
	if !active || s.audio == nil {
		return nil // audio outside a stream, or without playback, is discarded
	}
	s.audio.Push(audioChunk{timestamp: int64(binary.BigEndian.Uint64(plain[1:9])), data: plain[13:], format: format})
	return nil
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("encode %T: %v", v, err)) // only called with plain maps and structs
	}
	return b
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
