package main

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
)

// A minimal server side of RFC 6455 WebSocket, enough for Sendspin: text and
// binary messages, fragmentation, ping/pong and close.

const (
	wsText   = 0x1
	wsBinary = 0x2
	wsClose  = 0x8
	wsPing   = 0x9
	wsPong   = 0xA

	wsMaxMessage = 1 << 20 // larger messages close the connection
	wsGUID       = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
)

var errWSClosed = errors.New("websocket closed by the peer")

type wsConn struct {
	conn net.Conn
	br   *bufio.Reader

	wmu sync.Mutex // serialises writes
}

// upgradeWebSocket answers a WebSocket upgrade request. A request with an
// Origin header is refused, as the Sendspin specification demands of clients.
func upgradeWebSocket(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	if r.Header.Get("Origin") != "" {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return nil, errors.New("upgrade request carries an Origin header")
	}
	if !headerHasToken(r.Header, "Connection", "upgrade") || !headerHasToken(r.Header, "Upgrade", "websocket") ||
		r.Method != http.MethodGet || r.Header.Get("Sec-WebSocket-Version") != "13" {
		http.Error(w, "websocket upgrade required", http.StatusBadRequest)
		return nil, errors.New("not a websocket upgrade request")
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		http.Error(w, "missing key", http.StatusBadRequest)
		return nil, errors.New("upgrade request without Sec-WebSocket-Key")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "cannot hijack", http.StatusInternalServerError)
		return nil, errors.New("response writer cannot be hijacked")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, fmt.Errorf("hijack connection: %w", err)
	}
	sum := sha1.Sum([]byte(key + wsGUID))
	resp := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " +
		base64.StdEncoding.EncodeToString(sum[:]) + "\r\n\r\n"
	if _, err := rw.WriteString(resp); err != nil {
		conn.Close()
		return nil, fmt.Errorf("answer upgrade: %w", err)
	}
	if err := rw.Flush(); err != nil {
		conn.Close()
		return nil, fmt.Errorf("answer upgrade: %w", err)
	}
	return &wsConn{conn: conn, br: rw.Reader}, nil
}

func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

// ReadMessage returns the next complete text or binary message. Pings are
// answered and pongs skipped on the way.
func (c *wsConn) ReadMessage() (opcode int, data []byte, err error) {
	var msg []byte
	msgOp := 0
	for {
		fin, op, payload, err := c.readFrame()
		if err != nil {
			return 0, nil, err
		}
		switch op {
		case wsPing:
			if err := c.writeFrame(wsPong, payload); err != nil {
				return 0, nil, err
			}
			continue
		case wsPong:
			continue
		case wsClose:
			_ = c.writeFrame(wsClose, payload)
			return 0, nil, errWSClosed
		case wsText, wsBinary:
			if msgOp != 0 {
				return 0, nil, errors.New("websocket: new message while another is unfinished")
			}
			msgOp = op
		case 0x0: // continuation
			if msgOp == 0 {
				return 0, nil, errors.New("websocket: continuation without a message")
			}
		default:
			return 0, nil, fmt.Errorf("websocket: unsupported opcode %#x", op)
		}
		if len(msg)+len(payload) > wsMaxMessage {
			return 0, nil, fmt.Errorf("websocket: message larger than %d bytes", wsMaxMessage)
		}
		msg = append(msg, payload...)
		if fin {
			return msgOp, msg, nil
		}
	}
}

// readFrame reads one frame; frames from a client must be masked.
func (c *wsConn) readFrame() (fin bool, op int, payload []byte, err error) {
	var h [2]byte
	if _, err := io.ReadFull(c.br, h[:]); err != nil {
		return false, 0, nil, err
	}
	fin = h[0]&0x80 != 0
	if h[0]&0x70 != 0 {
		return false, 0, nil, errors.New("websocket: reserved bits set")
	}
	op = int(h[0] & 0x0F)
	if h[1]&0x80 == 0 {
		return false, 0, nil, errors.New("websocket: unmasked frame from the client")
	}
	n := uint64(h[1] & 0x7F)
	switch n {
	case 126:
		var b [2]byte
		if _, err := io.ReadFull(c.br, b[:]); err != nil {
			return false, 0, nil, err
		}
		n = uint64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err := io.ReadFull(c.br, b[:]); err != nil {
			return false, 0, nil, err
		}
		n = binary.BigEndian.Uint64(b[:])
	}
	if n > wsMaxMessage {
		return false, 0, nil, fmt.Errorf("websocket: frame of %d bytes is too large", n)
	}
	if op >= 0x8 && (n > 125 || !fin) {
		return false, 0, nil, errors.New("websocket: invalid control frame")
	}
	var mask [4]byte
	if _, err := io.ReadFull(c.br, mask[:]); err != nil {
		return false, 0, nil, err
	}
	payload = make([]byte, n)
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return false, 0, nil, err
	}
	for i := range payload {
		payload[i] ^= mask[i%4]
	}
	return fin, op, payload, nil
}

// WriteMessage sends one text or binary message.
func (c *wsConn) WriteMessage(opcode int, data []byte) error {
	return c.writeFrame(opcode, data)
}

func (c *wsConn) writeFrame(op int, payload []byte) error {
	header := []byte{0x80 | byte(op)}
	switch n := len(payload); {
	case n < 126:
		header = append(header, byte(n))
	case n <= 0xFFFF:
		header = append(header, 126, byte(n>>8), byte(n))
	default:
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(n))
		header = append(header, 127)
		header = append(header, b[:]...)
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if _, err := c.conn.Write(append(header, payload...)); err != nil {
		return fmt.Errorf("websocket write: %w", err)
	}
	return nil
}

// Close ends the connection with a normal close.
func (c *wsConn) Close() error {
	_ = c.writeFrame(wsClose, []byte{0x03, 0xE8}) // 1000
	return c.conn.Close()
}

func (c *wsConn) RemoteAddr() net.Addr { return c.conn.RemoteAddr() }
