package main

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// wsTestClient is a bare-bones WebSocket client over a raw connection.
type wsTestClient struct {
	conn net.Conn
	br   *bufio.Reader
}

// dialWS opens a connection to a test server and sends the upgrade request.
func dialWS(t *testing.T, srv *httptest.Server, extraHeaders string) (*wsTestClient, string) {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second)) // a test that waits for a message that never comes fails instead of hanging
	req := "GET /sendspin HTTP/1.1\r\nHost: test\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n" + extraHeaders + "\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	var headers strings.Builder
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "\r\n" {
			break
		}
		headers.WriteString(line)
	}
	return &wsTestClient{conn: conn, br: br}, status + headers.String()
}

// send writes one masked frame.
func (c *wsTestClient) send(t *testing.T, fin bool, op int, payload []byte) {
	t.Helper()
	b0 := byte(op)
	if fin {
		b0 |= 0x80
	}
	frame := []byte{b0}
	switch n := len(payload); {
	case n < 126:
		frame = append(frame, 0x80|byte(n))
	case n <= 0xFFFF:
		frame = append(frame, 0x80|126, byte(n>>8), byte(n))
	default:
		var l [8]byte
		binary.BigEndian.PutUint64(l[:], uint64(n))
		frame = append(frame, 0x80|127)
		frame = append(frame, l[:]...)
	}
	mask := []byte{1, 2, 3, 4}
	frame = append(frame, mask...)
	for i, b := range payload {
		frame = append(frame, b^mask[i%4])
	}
	if _, err := c.conn.Write(frame); err != nil {
		t.Fatal(err)
	}
}

// receive reads one unmasked frame from the server.
func (c *wsTestClient) receive(t *testing.T) (op int, payload []byte) {
	t.Helper()
	var h [2]byte
	if _, err := io.ReadFull(c.br, h[:]); err != nil {
		t.Fatal(err)
	}
	n := int(h[1] & 0x7F)
	switch n {
	case 126:
		var b [2]byte
		io.ReadFull(c.br, b[:])
		n = int(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		io.ReadFull(c.br, b[:])
		n = int(binary.BigEndian.Uint64(b[:]))
	}
	payload = make([]byte, n)
	if _, err := io.ReadFull(c.br, payload); err != nil {
		t.Fatal(err)
	}
	return int(h[0] & 0x0F), payload
}

type serverResult struct {
	op   int
	data []byte
	err  error
}

// echoServer upgrades, reads one message and reports it, then echoes it.
func echoServer(t *testing.T) (*httptest.Server, chan serverResult) {
	t.Helper()
	results := make(chan serverResult, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgradeWebSocket(w, r)
		if err != nil {
			return
		}
		defer c.conn.Close()
		op, data, err := c.ReadMessage()
		results <- serverResult{op, data, err}
		if err == nil {
			c.WriteMessage(op, data)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, results
}

func TestUpgradeAnswersWithTheKeyOfRFC6455(t *testing.T) {
	srv, _ := echoServer(t)
	_, resp := dialWS(t, srv, "")
	if !strings.HasPrefix(resp, "HTTP/1.1 101") || !strings.Contains(resp, "Sec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=") {
		t.Errorf("response = %q", resp)
	}
}

func TestUpgradeWithOriginIsRefused(t *testing.T) {
	srv, _ := echoServer(t)
	_, resp := dialWS(t, srv, "Origin: http://evil.example\r\n")
	if !strings.HasPrefix(resp, "HTTP/1.1 403") {
		t.Errorf("response = %q, want 403", resp)
	}
}

func TestUpgradeNeedsAWebSocketRequest(t *testing.T) {
	srv, _ := echoServer(t)
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", resp.StatusCode)
	}
}

func TestTextAndBinaryMessagesRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		op      int
		payload []byte
	}{
		{wsText, []byte(`{"type":"client/init"}`)},
		{wsBinary, make([]byte, 300)},   // 16-bit length
		{wsBinary, make([]byte, 70000)}, // 64-bit length
	} {
		srv, results := echoServer(t)
		c, _ := dialWS(t, srv, "")
		c.send(t, true, tc.op, tc.payload)
		got := <-results
		if got.err != nil || got.op != tc.op || len(got.data) != len(tc.payload) {
			t.Errorf("server got op %d, %d bytes, err %v; want op %d, %d bytes", got.op, len(got.data), got.err, tc.op, len(tc.payload))
		}
		if op, echo := c.receive(t); op != tc.op || len(echo) != len(tc.payload) {
			t.Errorf("echo op %d, %d bytes, want op %d, %d bytes", op, len(echo), tc.op, len(tc.payload))
		}
	}
}

func TestFragmentedMessageIsReassembledAndPingsAreAnswered(t *testing.T) {
	srv, results := echoServer(t)
	c, _ := dialWS(t, srv, "")
	c.send(t, false, wsText, []byte("hel"))
	c.send(t, true, wsPing, []byte("p")) // a control frame between fragments
	if op, payload := c.receive(t); op != wsPong || string(payload) != "p" {
		t.Errorf("answer to ping: op %d %q, want pong p", op, payload)
	}
	c.send(t, true, 0x0, []byte("lo"))
	if got := <-results; got.err != nil || got.op != wsText || string(got.data) != "hello" {
		t.Errorf("server got %+v, want the text hello", got)
	}
}

func TestCloseIsAnsweredAndReported(t *testing.T) {
	srv, results := echoServer(t)
	c, _ := dialWS(t, srv, "")
	c.send(t, true, wsClose, []byte{0x03, 0xE8})
	if got := <-results; got.err != errWSClosed {
		t.Errorf("err = %v, want errWSClosed", got.err)
	}
	if op, _ := c.receive(t); op != wsClose {
		t.Errorf("answer op = %d, want close", op)
	}
}

func TestUnmaskedFrameFromTheClientIsAnError(t *testing.T) {
	srv, results := echoServer(t)
	c, _ := dialWS(t, srv, "")
	if _, err := c.conn.Write([]byte{0x81, 0x02, 'h', 'i'}); err != nil { // no mask bit
		t.Fatal(err)
	}
	if got := <-results; got.err == nil {
		t.Error("an unmasked client frame must be an error")
	}
}
