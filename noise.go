package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
)

// The Noise handshake of Sendspin: Noise_KKpsk2_25519_AESGCM_SHA256, built
// from the standard library. The server is the initiator and the client the
// responder; both static keys are known beforehand and a pre-shared key is
// mixed in at the end of the second message.
// https://noiseprotocol.org/noise.html

const (
	noiseProtocolName = "Noise_KKpsk2_25519_AESGCM_SHA256"
	noiseHashLen      = sha256.Size
	noiseDHLen        = 32
	noiseTagLen       = 16
)

var errNoiseDecrypt = errors.New("noise: authentication failed")

// noiseCipher is a CipherState: a key and the counter that forms the nonce.
type noiseCipher struct {
	aead cipher.AEAD
	n    uint64
}

func newNoiseCipher(key []byte) (*noiseCipher, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("noise: cipher key: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("noise: cipher: %w", err)
	}
	return &noiseCipher{aead: aead}, nil
}

// nonce is 32 zero bits followed by the counter, big endian (AESGCM in Noise).
func (c *noiseCipher) nonce() []byte {
	var n [12]byte
	binary.BigEndian.PutUint64(n[4:], c.n)
	return n[:]
}

func (c *noiseCipher) Encrypt(ad, plaintext []byte) ([]byte, error) {
	if c.n == ^uint64(0) {
		return nil, errors.New("noise: nonce space exhausted")
	}
	out := c.aead.Seal(nil, c.nonce(), plaintext, ad)
	c.n++
	return out, nil
}

func (c *noiseCipher) Decrypt(ad, ciphertext []byte) ([]byte, error) {
	if c.n == ^uint64(0) {
		return nil, errors.New("noise: nonce space exhausted")
	}
	out, err := c.aead.Open(nil, c.nonce(), ciphertext, ad)
	if err != nil {
		return nil, errNoiseDecrypt
	}
	c.n++
	return out, nil
}

// symmetricState is the handshake's running hash and chaining key.
type symmetricState struct {
	ck, h  [noiseHashLen]byte
	cipher *noiseCipher // nil until a key has been mixed in
}

func newSymmetricState() symmetricState {
	var s symmetricState
	// the protocol name is exactly as long as the hash, so it is used as is
	copy(s.h[:], noiseProtocolName)
	s.ck = s.h
	return s
}

func (s *symmetricState) mixHash(data []byte) {
	h := sha256.New()
	h.Write(s.h[:])
	h.Write(data)
	copy(s.h[:], h.Sum(nil))
}

// hkdf is the HKDF of the Noise specification, with up to three outputs.
func hkdf(chainingKey [noiseHashLen]byte, input []byte, outputs int) [][noiseHashLen]byte {
	mac := func(key, data []byte) []byte {
		m := hmac.New(sha256.New, key)
		m.Write(data)
		return m.Sum(nil)
	}
	temp := mac(chainingKey[:], input)
	out := make([][noiseHashLen]byte, outputs)
	var prev []byte
	for i := range out {
		prev = mac(temp, append(append([]byte(nil), prev...), byte(i+1)))
		copy(out[i][:], prev)
	}
	return out
}

func (s *symmetricState) mixKey(input []byte) error {
	out := hkdf(s.ck, input, 2)
	s.ck = out[0]
	c, err := newNoiseCipher(out[1][:])
	if err != nil {
		return err
	}
	s.cipher = c
	return nil
}

func (s *symmetricState) mixKeyAndHash(input []byte) error {
	out := hkdf(s.ck, input, 3)
	s.ck = out[0]
	s.mixHash(out[1][:])
	c, err := newNoiseCipher(out[2][:])
	if err != nil {
		return err
	}
	s.cipher = c
	return nil
}

func (s *symmetricState) encryptAndHash(plaintext []byte) ([]byte, error) {
	if s.cipher == nil {
		s.mixHash(plaintext)
		return plaintext, nil
	}
	ct, err := s.cipher.Encrypt(s.h[:], plaintext)
	if err != nil {
		return nil, err
	}
	s.mixHash(ct)
	return ct, nil
}

func (s *symmetricState) decryptAndHash(ciphertext []byte) ([]byte, error) {
	if s.cipher == nil {
		s.mixHash(ciphertext)
		return ciphertext, nil
	}
	pt, err := s.cipher.Decrypt(s.h[:], ciphertext)
	if err != nil {
		return nil, err
	}
	s.mixHash(ciphertext)
	return pt, nil
}

// noiseResponder is the client's side of the handshake.
type noiseResponder struct {
	ss        symmetricState
	s         *ecdh.PrivateKey // our static key
	rs        *ecdh.PublicKey  // the initiator's static key
	re        *ecdh.PublicKey  // the initiator's ephemeral key
	ephemeral func() (*ecdh.PrivateKey, error)
}

// newNoiseResponder starts the handshake with the prologue and the known
// static keys of both sides. ephemeral makes the key for message two; it is
// a parameter so that tests can fix it.
func newNoiseResponder(prologue []byte, s *ecdh.PrivateKey, rs *ecdh.PublicKey, ephemeral func() (*ecdh.PrivateKey, error)) *noiseResponder {
	r := &noiseResponder{ss: newSymmetricState(), s: s, rs: rs, ephemeral: ephemeral}
	r.ss.mixHash(prologue)
	// pre-messages: the initiator's static key, then ours
	r.ss.mixHash(rs.Bytes())
	r.ss.mixHash(s.PublicKey().Bytes())
	return r
}

// ReadMessage1 processes "e, es, ss" and returns the payload. It decrypts
// without the pre-shared key, which is mixed in only by message two.
func (r *noiseResponder) ReadMessage1(msg []byte) ([]byte, error) {
	if len(msg) < noiseDHLen+noiseTagLen {
		return nil, fmt.Errorf("noise: first message of %d bytes is too short", len(msg))
	}
	re, err := ecdh.X25519().NewPublicKey(msg[:noiseDHLen])
	if err != nil {
		return nil, fmt.Errorf("noise: initiator ephemeral key: %w", err)
	}
	r.re = re
	r.ss.mixHash(msg[:noiseDHLen])
	if err := r.ss.mixKey(msg[:noiseDHLen]); err != nil { // the psk modifier mixes every ephemeral key
		return nil, err
	}
	es, err := r.s.ECDH(re)
	if err != nil {
		return nil, fmt.Errorf("noise: es: %w", err)
	}
	if err := r.ss.mixKey(es); err != nil {
		return nil, err
	}
	ss, err := r.s.ECDH(r.rs)
	if err != nil {
		return nil, fmt.Errorf("noise: ss: %w", err)
	}
	if err := r.ss.mixKey(ss); err != nil {
		return nil, err
	}
	return r.ss.decryptAndHash(msg[noiseDHLen:])
}

// Hash is the handshake hash. After the second message it is the prologue of
// a later re-handshake.
func (r *noiseResponder) Hash() []byte { return append([]byte(nil), r.ss.h[:]...) }

// WriteMessage2 processes "e, ee, se, psk", returns the message, and splits
// the state into the ciphers for sending and receiving.
func (r *noiseResponder) WriteMessage2(psk, payload []byte) (msg []byte, send, recv *noiseCipher, err error) {
	e, err := r.ephemeral()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("noise: ephemeral key: %w", err)
	}
	epub := e.PublicKey().Bytes()
	msg = append(msg, epub...)
	r.ss.mixHash(epub)
	if err := r.ss.mixKey(epub); err != nil {
		return nil, nil, nil, err
	}
	ee, err := e.ECDH(r.re)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("noise: ee: %w", err)
	}
	if err := r.ss.mixKey(ee); err != nil {
		return nil, nil, nil, err
	}
	se, err := e.ECDH(r.rs)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("noise: se: %w", err)
	}
	if err := r.ss.mixKey(se); err != nil {
		return nil, nil, nil, err
	}
	if err := r.ss.mixKeyAndHash(psk); err != nil {
		return nil, nil, nil, err
	}
	ct, err := r.ss.encryptAndHash(payload)
	if err != nil {
		return nil, nil, nil, err
	}
	msg = append(msg, ct...)

	keys := hkdf(r.ss.ck, nil, 2)
	initiatorToResponder, err := newNoiseCipher(keys[0][:])
	if err != nil {
		return nil, nil, nil, err
	}
	responderToInitiator, err := newNoiseCipher(keys[1][:])
	if err != nil {
		return nil, nil, nil, err
	}
	return msg, responderToInitiator, initiatorToResponder, nil
}

// newEphemeralKey makes a fresh X25519 key.
func newEphemeralKey() (*ecdh.PrivateKey, error) {
	return ecdh.X25519().GenerateKey(rand.Reader)
}

// sentinelPSK is the published constant used when no pre-shared key applies:
// it gives no authentication, only the encryption of the handshake.
func sentinelPSK() []byte {
	sum := sha256.Sum256([]byte("sendspin-sentinel-psk-v1"))
	return sum[:]
}

// pskID names a pre-shared key without revealing it.
func pskID(psk []byte) string {
	sum := sha256.Sum256(append([]byte("sendspin-psk-id-v1"), psk...))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
