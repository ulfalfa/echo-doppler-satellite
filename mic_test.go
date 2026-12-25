package main

import (
	"bytes"
	"io"
	"net"
	"testing"
	"time"
)

func TestSubscriberReceivesMicrophoneAudio(t *testing.T) {
	hub := newHubForTest()
	sub := hub.subscribe()
	defer sub.Close()

	audio := bytes.Repeat([]byte{7, 9}, 2000) // 4000 bytes: several chunks plus a partial one
	go hub.pump(bytes.NewReader(audio))

	got := make([]byte, 0, len(audio))
	buf := make([]byte, 300)
	for len(got) < len(audio) {
		n, err := sub.Read(buf)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		got = append(got, buf[:n]...)
	}
	if !bytes.Equal(got, audio) {
		t.Errorf("received %d bytes, want %d identical bytes", len(got), len(audio))
	}
}

func TestCloseUnblocksRead(t *testing.T) {
	hub := newHubForTest()
	sub := hub.subscribe()
	result := make(chan error, 1)
	go func() {
		_, err := sub.Read(make([]byte, 16))
		result <- err
	}()
	time.Sleep(20 * time.Millisecond)
	sub.Close()
	select {
	case err := <-result:
		if err != io.EOF {
			t.Errorf("err = %v, want io.EOF", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Read stayed blocked after Close")
	}
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if len(hub.subs) != 0 {
		t.Error("closed subscriber is still registered")
	}
}

func TestSlowSubscriberDoesNotBlockMicrophone(t *testing.T) {
	hub := newHubForTest()
	sub := hub.subscribe() // never read
	defer sub.Close()
	done := make(chan struct{})
	go func() {
		hub.pump(bytes.NewReader(make([]byte, micChunkBytes*(micQueueChunks+50))))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("pump blocked on a subscriber that does not read")
	}
}

func TestWakeConnectionStartsSessionWithMicrophoneAudio(t *testing.T) {
	plat := &fakePlatform{}
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)
	ha.subscribeVoice()
	waitFor(t, "subscription", func() bool { return sat.activeClient() != nil })

	hub := sat.mic
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go sat.serveWake(ln)

	detector, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer detector.Close()
	if _, err := detector.Write([]byte("hey_jarvis\n")); err != nil {
		t.Fatal(err)
	}
	acceptStart(t, ha, "Hey Jarvis")

	// audio longer than the 3 s the detector forwards (3 s = 96000 bytes)
	chunk := bytes.Repeat([]byte{5}, micChunkBytes)
	total := 0
	for total < 120000 {
		hub.dispatch(append([]byte(nil), chunk...))
		total += len(chunk)
	}
	ha.send(msgVoiceEvent, eventFrame(evRunStart))
	forwarded := 0
	for forwarded < total {
		m, err := parseMessage(ha.expect(msgVoiceAudio))
		if err != nil {
			t.Fatal(err)
		}
		forwarded += len(m[1].b)
	}
	if forwarded <= 96000 {
		t.Errorf("forwarded %d audio bytes, want more than the 96000 the detector forwards", forwarded)
	}
	ha.send(msgVoiceEvent, eventFrame(evSTTVADEnd))
	readAudio(t, ha) // end marker
	ha.send(msgVoiceEvent, eventFrame(evRunEnd))
	waitFor(t, "session to end", func() bool {
		hub.mu.Lock()
		defer hub.mu.Unlock()
		return len(hub.subs) == 0
	})
}

func TestMutedMicrophoneDeliversNothing(t *testing.T) {
	hub := newHubForTest()
	sub := hub.subscribe()
	defer sub.Close()
	hub.SetMuted(true)
	hub.dispatch([]byte{1, 2, 3})
	select {
	case <-sub.ch:
		t.Error("subscriber received audio while muted")
	default:
	}
	hub.SetMuted(false)
	hub.dispatch([]byte{4})
	if got := <-sub.ch; len(got) != 1 || got[0] != 4 {
		t.Errorf("after unmuting got %v, want [4]", got)
	}
}
