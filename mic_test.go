package main

import (
	"bytes"
	"context"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newHubForTest() *micHub { return newMicHub(log.New(io.Discard, "", 0), 0.97) }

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

func TestDetectorReceivesAudio(t *testing.T) {
	hub := newHubForTest()
	out := filepath.Join(t.TempDir(), "detector.out")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go hub.superviseDetector(ctx, detectorConfig{binary: "/bin/sh", prefix: []string{"-c", "cat > " + out + "; : "}})
	time.Sleep(200 * time.Millisecond) // let the child start

	audio := bytes.Repeat([]byte{1, 2, 3, 4}, micChunkBytes/2) // exactly 2 chunks
	hub.pump(bytes.NewReader(audio))
	waitFor(t, "detector to receive audio", func() bool {
		data, err := os.ReadFile(out)
		return err == nil && bytes.Equal(data, audio)
	})
}

func TestDetectorIsRestarted(t *testing.T) {
	hub := newHubForTest()
	marker := filepath.Join(t.TempDir(), "starts")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go hub.superviseDetector(ctx, detectorConfig{binary: "/bin/sh", prefix: []string{"-c", "echo x >> " + marker}})
	waitFor(t, "second start", func() bool {
		data, _ := os.ReadFile(marker)
		return strings.Count(string(data), "x") >= 2
	})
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
	acceptStart(t, ha)

	// audio longer than the 3 s the detector forwards (3 s = 96000 bytes)
	chunk := bytes.Repeat([]byte{5}, micChunkBytes)
	total := 0
	for total < 120000 {
		hub.dispatch(append([]byte(nil), chunk...))
		total += len(chunk)
	}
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
	select {
	case <-hub.detector:
		t.Error("detector received audio while muted")
	default:
	}
	hub.SetMuted(false)
	hub.dispatch([]byte{4})
	if got := <-sub.ch; len(got) != 1 || got[0] != 4 {
		t.Errorf("after unmuting got %v, want [4]", got)
	}
}

func TestCutoffChangeRestartsDetectorWithNewCutoff(t *testing.T) {
	hub := newHubForTest()
	marker := filepath.Join(t.TempDir(), "cutoffs")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// the cutoff becomes $0 of the script
	go hub.superviseDetector(ctx, detectorConfig{binary: "/bin/sh", prefix: []string{"-c", `echo "$0 $1" >> ` + marker + "; sleep 30"}, suffix: []string{"127.0.0.1"}})
	waitFor(t, "first start", func() bool {
		data, _ := os.ReadFile(marker)
		return strings.Contains(string(data), "0.97 127.0.0.1")
	})
	hub.SetCutoff(0.95)
	waitFor(t, "restart with the new cutoff", func() bool {
		data, _ := os.ReadFile(marker)
		return strings.Contains(string(data), "0.95 127.0.0.1")
	})
}
