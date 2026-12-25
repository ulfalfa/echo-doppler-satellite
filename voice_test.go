package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"sync"
	"testing"
	"time"
)

// startVoice subscribes a fake Home Assistant and starts runVoice on the
// given microphone source. The returned channel delivers runVoice's result.
func startVoice(t *testing.T, sat *satellite, ha *fakeHA, mic io.ReadCloser) chan error {
	t.Helper()
	ha.subscribeVoice()
	waitFor(t, "subscription", func() bool { return sat.activeClient() != nil })
	done := make(chan error, 1)
	go func() { done <- runVoiceOnce(sat, mic, "jarvis") }()
	return done
}

// runVoiceOnce runs a first turn and ignores the follow-up conversation.
func runVoiceOnce(sat *satellite, audio io.ReadCloser, phrase string) error {
	_, err := sat.runVoice(audio, phrase, "")
	return err
}

func result(t *testing.T, done chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("runVoice did not return")
	}
	return nil
}

// readAudio collects VoiceAssistantAudio frames until the end marker.
func readAudio(t *testing.T, ha *fakeHA) (data []byte) {
	t.Helper()
	for {
		m, err := parseMessage(ha.expect(msgVoiceAudio))
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, m[1].b...)
		if m.boolean(2) {
			return data
		}
	}
}

func acceptStart(t *testing.T, ha *fakeHA, phrase string) {
	t.Helper()
	m, err := parseMessage(ha.expect(msgVoiceRequest))
	if err != nil {
		t.Fatal(err)
	}
	if !m.boolean(1) {
		t.Error("voice request: start = false")
	}
	if m.str(5) != phrase {
		t.Errorf("wake word phrase = %q, want %q", m.str(5), phrase)
	}
	if m.uvarint(3) != 0 {
		t.Errorf("flags = %d, want 0 (wake word already detected on the device)", m.uvarint(3))
	}
	ha.send(msgVoiceResponse, nil) // port 0, no error: audio over the API
}

func TestFullConversation(t *testing.T) {
	plat := &fakePlatform{}
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)

	mic := bytes.Repeat([]byte{0x11, 0x22}, 1500) // 3000 bytes, then EOF
	done := startVoice(t, sat, ha, io.NopCloser(bytes.NewReader(mic)))

	acceptStart(t, ha, "jarvis")
	if got := readAudio(t, ha); !bytes.Equal(got, mic) {
		t.Errorf("forwarded %d audio bytes, want %d identical bytes", len(got), len(mic))
	}

	ha.send(msgVoiceEvent, eventFrame(evRunStart))
	ha.send(msgVoiceEvent, eventFrame(evSTTVADEnd))
	ha.send(msgVoiceEvent, eventFrame(evSTTEnd, "text", "wie spät ist es"))
	ha.send(msgVoiceEvent, eventFrame(evIntentEnd, "speech", "Es ist drei Uhr"))
	ha.send(msgVoiceEvent, eventFrame(evTTSStart, "text", "Es ist drei Uhr"))
	ha.send(msgVoiceEvent, eventFrame(evTTSEnd, "url", "http://ha.local:8123/api/tts_proxy/x.mp3"))

	finished, err := parseMessage(ha.expect(msgVoiceAnnounceFinished))
	if err != nil {
		t.Fatal(err)
	}
	if !finished.boolean(1) {
		t.Error("announce finished: success = false")
	}
	ha.send(msgVoiceEvent, eventFrame(evRunEnd))

	if err := result(t, done); err != nil {
		t.Fatalf("runVoice: %v", err)
	}
	played := plat.playedURLs()
	leds := sessionLEDs(sat)
	if len(played) != 1 || played[0] != "http://ha.local:8123/api/tts_proxy/x.mp3" {
		t.Errorf("played = %v", played)
	}
	if len(leds) == 0 || leds[len(leds)-1] != ledOff {
		t.Errorf("led patterns = %v, want to end with %q", leds, ledOff)
	}
}

func TestEndOfSpeechStopsAudio(t *testing.T) {
	plat := &fakePlatform{}
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)

	pr, pw := io.Pipe() // microphone that never ends on its own
	done := startVoice(t, sat, ha, pr)
	acceptStart(t, ha, "jarvis")

	if _, err := pw.Write(bytes.Repeat([]byte{1}, 2048)); err != nil {
		t.Fatal(err)
	}
	ha.send(msgVoiceEvent, eventFrame(evRunStart))
	ha.send(msgVoiceEvent, eventFrame(evSTTVADEnd))

	var got []byte
	for {
		m, err := parseMessage(ha.expect(msgVoiceAudio))
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, m[1].b...)
		if m.boolean(2) {
			break
		}
	}
	if len(got) != 2048 {
		t.Errorf("got %d audio bytes before the end marker, want 2048", len(got))
	}
	ha.send(msgVoiceEvent, eventFrame(evRunEnd))
	if err := result(t, done); err != nil {
		t.Fatalf("runVoice: %v", err)
	}
	if _, err := pw.Write([]byte{1}); err == nil {
		t.Error("microphone source should be closed after the session")
	}
}

func TestAssistErrorEvent(t *testing.T) {
	plat := &fakePlatform{}
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)
	done := startVoice(t, sat, ha, io.NopCloser(bytes.NewReader(make([]byte, 100))))
	acceptStart(t, ha, "jarvis")
	readAudio(t, ha)

	ha.send(msgVoiceEvent, eventFrame(evError, "code", "stt-no-text-recognized", "message", "no text"))
	err := result(t, done)
	if err == nil {
		t.Fatal("expected an error")
	}
	leds := sessionLEDs(sat)
	if len(leds) < 3 || leds[0] != ledListening || leds[len(leds)-2] != ledError || leds[len(leds)-1] != ledOff {
		t.Errorf("led patterns = %v, want listening, error, off", leds)
	}
}

func TestStartRefused(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	ha := connectHA(t, sat)
	done := startVoice(t, sat, ha, io.NopCloser(bytes.NewReader(nil)))
	ha.expect(msgVoiceRequest)
	var refuse pbWriter
	refuse.boolean(2, true)
	ha.send(msgVoiceResponse, &refuse)
	if err := result(t, done); err == nil {
		t.Error("expected an error when Home Assistant refuses the pipeline")
	}
}

func TestUDPAudioRequestIsRejected(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	ha := connectHA(t, sat)
	done := startVoice(t, sat, ha, io.NopCloser(bytes.NewReader(nil)))
	ha.expect(msgVoiceRequest)
	var udp pbWriter
	udp.uvarint(1, 12345)
	ha.send(msgVoiceResponse, &udp)
	if err := result(t, done); err == nil {
		t.Error("expected an error for a UDP audio port")
	}
}

func TestNoClient(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	err := runVoiceOnce(sat, io.NopCloser(bytes.NewReader(nil)), "jarvis")
	if !errors.Is(err, errNoClient) {
		t.Errorf("err = %v, want errNoClient", err)
	}
}

func TestSecondSessionIsRefusedWhileBusy(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	ha := connectHA(t, sat)
	pr, pw := io.Pipe()
	defer pw.Close()
	done := startVoice(t, sat, ha, pr)
	ha.expect(msgVoiceRequest)

	err := runVoiceOnce(sat, io.NopCloser(bytes.NewReader(nil)), "jarvis")
	if !errors.Is(err, errVoiceBusy) {
		t.Errorf("err = %v, want errVoiceBusy", err)
	}
	ha.conn.Close() // ends the first session
	<-done
}

func TestPlaybackFailureIsReported(t *testing.T) {
	plat := &fakePlatform{playErr: errors.New("no sound")}
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)
	done := startVoice(t, sat, ha, io.NopCloser(bytes.NewReader(make([]byte, 64))))
	acceptStart(t, ha, "jarvis")
	readAudio(t, ha)
	ha.send(msgVoiceEvent, eventFrame(evRunStart))
	ha.send(msgVoiceEvent, eventFrame(evTTSEnd, "url", "http://x/y.mp3"))
	finished, err := parseMessage(ha.expect(msgVoiceAnnounceFinished))
	if err != nil {
		t.Fatal(err)
	}
	if finished.boolean(1) {
		t.Error("announce finished must report success = false after a playback error")
	}
	ha.send(msgVoiceEvent, eventFrame(evRunEnd))
	if err := result(t, done); err != nil {
		t.Fatalf("runVoice: %v", err)
	}
}

// playing reports how many URLs the fake player has been given.
func (p *fakePlatform) playing() int {
	played := p.playedURLs()
	return len(played)
}

func TestWakeUpInterruptsTheSpokenAnswer(t *testing.T) {
	plat := &fakePlatform{playBlock: true}
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)
	first := startVoice(t, sat, ha, io.NopCloser(bytes.NewReader(make([]byte, 64))))
	acceptStart(t, ha, "jarvis")
	readAudio(t, ha)
	ha.send(msgVoiceEvent, eventFrame(evRunStart))
	ha.send(msgVoiceEvent, eventFrame(evTTSStart, "text", "long answer"))
	ha.send(msgVoiceEvent, eventFrame(evTTSEnd, "url", "http://x/long.mp3"))
	waitFor(t, "the answer to be playing", func() bool { return plat.playing() == 1 })

	second := make(chan error, 1)
	go func() { second <- runVoiceOnce(sat, io.NopCloser(bytes.NewReader(nil)), "second") }()
	acceptStart(t, ha, "second") // the new session starts after the old one ended
	if err := result(t, first); !errors.Is(err, context.Canceled) {
		t.Errorf("first session ended with %v, want context.Canceled", err)
	}
	plat.mu.Lock()
	interrupted := plat.playInterrupted
	plat.mu.Unlock()
	if interrupted != 1 {
		t.Errorf("playback interrupted %d times, want 1", interrupted)
	}
	ha.send(msgVoiceEvent, eventFrame(evRunStart))
	ha.send(msgVoiceEvent, eventFrame(evRunEnd))
	if err := result(t, second); err != nil {
		t.Errorf("second session: %v", err)
	}
}

func TestWakeUpDoesNotInterruptBeforeTheAnswer(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	ha := connectHA(t, sat)
	pr, pw := io.Pipe()
	defer pw.Close()
	first := startVoice(t, sat, ha, pr)
	acceptStart(t, ha, "jarvis")
	ha.send(msgVoiceEvent, eventFrame(evRunStart))
	ha.send(msgVoiceEvent, eventFrame(evIntentStart)) // thinking, nothing spoken yet

	err := runVoiceOnce(sat, io.NopCloser(bytes.NewReader(nil)), "second")
	if !errors.Is(err, errVoiceBusy) {
		t.Errorf("second session: %v, want errVoiceBusy", err)
	}
	ha.conn.Close() // the connection is gone: the first session ends at once
	if err := result(t, first); !errors.Is(err, context.Canceled) {
		t.Errorf("first session ended with %v, want context.Canceled", err)
	}
}

func TestEventsBeforeRunStartAreIgnored(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	ha := connectHA(t, sat)
	pr, pw := io.Pipe()
	defer pw.Close()
	done := startVoice(t, sat, ha, pr)
	acceptStart(t, ha, "jarvis")

	ha.send(msgVoiceEvent, eventFrame(evRunEnd)) // left over from an interrupted session
	ha.send(msgPingRequest, nil)
	ha.expect(msgPingResponse) // the stale event was processed before this
	select {
	case err := <-done:
		t.Fatalf("a stale RUN_END ended the session: %v", err)
	default:
	}
	ha.send(msgVoiceEvent, eventFrame(evRunStart))
	ha.send(msgVoiceEvent, eventFrame(evRunEnd))
	if err := result(t, done); err != nil {
		t.Errorf("session: %v", err)
	}
}

func TestSpeechTurnsTheMusicDownAndUpAgain(t *testing.T) {
	plat := &fakePlatform{}
	sat := newSatelliteForTest(t, plat)
	var mu sync.Mutex
	var levels []float64
	sat.musicLevel = func(l float64) {
		mu.Lock()
		levels = append(levels, l)
		mu.Unlock()
	}
	ha := connectHA(t, sat)
	done := startVoice(t, sat, ha, io.NopCloser(bytes.NewReader(make([]byte, 64))))
	acceptStart(t, ha, "jarvis")
	readAudio(t, ha)
	ha.send(msgVoiceEvent, eventFrame(evRunStart))
	ha.send(msgVoiceEvent, eventFrame(evTTSEnd, "url", "http://x/y.mp3"))
	ha.expect(msgVoiceAnnounceFinished)
	ha.send(msgVoiceEvent, eventFrame(evRunEnd))
	if err := result(t, done); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []float64{duckListening, 0, 1}; !reflect.DeepEqual(levels, want) {
		t.Errorf("music levels = %v, want %v: lower while listening, silent while speaking, full again after", levels, want)
	}
}

func TestFollowUpQuestionContinuesConversation(t *testing.T) {
	plat := &fakePlatform{}
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)

	ha.subscribeVoice()
	waitFor(t, "subscription", func() bool { return sat.activeClient() != nil })
	type turn struct {
		followUp string
		err      error
	}
	first := make(chan turn, 1)
	go func() {
		f, err := sat.runVoice(io.NopCloser(bytes.NewReader(nil)), "jarvis", "")
		first <- turn{f, err}
	}()
	acceptStart(t, ha, "jarvis")
	readAudio(t, ha)
	ha.send(msgVoiceEvent, eventFrame(evRunStart))
	ha.send(msgVoiceEvent, eventFrame(evIntentEnd, "speech", "Welches Licht?", "continue_conversation", "1", "conversation_id", "conv-42"))
	ha.send(msgVoiceEvent, eventFrame(evTTSStart))
	ha.send(msgVoiceEvent, eventFrame(evTTSEnd, "url", "http://ha.local:8123/api/tts_proxy/q.mp3"))
	ha.expect(msgVoiceAnnounceFinished)
	ha.send(msgVoiceEvent, eventFrame(evRunEnd))

	select {
	case got := <-first:
		if got.err != nil || got.followUp != "conv-42" {
			t.Fatalf("first turn = (%q, %v), want (conv-42, nil)", got.followUp, got.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first turn did not return")
	}

	// the follow-up turn carries the conversation and ends quietly when nobody answers
	second := make(chan turn, 1)
	go func() {
		f, err := sat.runVoice(io.NopCloser(bytes.NewReader(nil)), "jarvis", "conv-42")
		second <- turn{f, err}
	}()
	m, err := parseMessage(ha.expect(msgVoiceRequest))
	if err != nil {
		t.Fatal(err)
	}
	if m.str(2) != "conv-42" {
		t.Errorf("conversation id = %q, want conv-42", m.str(2))
	}
	ha.send(msgVoiceResponse, nil)
	readAudio(t, ha)
	ha.send(msgVoiceEvent, eventFrame(evRunStart))
	ha.send(msgVoiceEvent, eventFrame(evError, "code", errNoSpeech, "message", "no text"))
	select {
	case got := <-second:
		if got.err != nil || got.followUp != "" {
			t.Fatalf("follow-up turn = (%q, %v), want (empty, nil)", got.followUp, got.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("follow-up turn did not return")
	}
	for _, led := range sessionLEDs(sat) {
		if led == ledError {
			t.Errorf("a follow-up without an answer showed the error pattern")
		}
	}
}

func TestActionButtonStopsRunningSession(t *testing.T) {
	plat := &fakePlatform{}
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)

	pr, pw := io.Pipe() // microphone that never ends on its own
	defer pw.Close()
	done := make(chan error, 1)
	ha.subscribeVoice()
	waitFor(t, "subscription", func() bool { return sat.activeClient() != nil })
	go func() {
		_, err := sat.runVoice(pr, "jarvis", "")
		done <- err
	}()
	acceptStart(t, ha, "jarvis")

	sat.actionButton(eventPress)
	if err := result(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("runVoice = %v, want context.Canceled", err)
	}
	if sat.stopVoice() {
		t.Error("a session is still registered after the stop")
	}
}
