package main

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"
)

func inputEventBytes(at time.Duration, typ, code uint16, value int32) []byte {
	b := make([]byte, inputEventSize)
	binary.LittleEndian.PutUint32(b[0:4], uint32(int32(at/time.Second)))
	binary.LittleEndian.PutUint32(b[4:8], uint32(int32(at%time.Second/time.Microsecond)))
	binary.LittleEndian.PutUint16(b[8:10], typ)
	binary.LittleEndian.PutUint16(b[10:12], code)
	binary.LittleEndian.PutUint32(b[12:16], uint32(value))
	return b
}

// pressStream is what the kernel reports for one press of the action button:
// down (value 0, the button is active low), then up after held.
func pressStream(start, held time.Duration) []byte {
	var out []byte
	out = append(out, inputEventBytes(start, evKey, keyHelp, 0)...)
	out = append(out, inputEventBytes(start, 0, 0, 0)...) // SYN
	out = append(out, inputEventBytes(start+held, evKey, keyHelp, 1)...)
	return append(out, inputEventBytes(start+held, 0, 0, 0)...)
}

func TestParseInputEvent(t *testing.T) {
	ev := parseInputEvent(inputEventBytes(1766640000*time.Second+270*time.Millisecond, evKey, keyHelp, 1))
	if ev.typ != evKey || ev.code != keyHelp || ev.value != 1 || ev.at != 1766640000*time.Second+270*time.Millisecond {
		t.Errorf("parsed %+v", ev)
	}
}

// subscribedForButton returns a satellite and a fake Home Assistant that
// watches states and the voice assistant.
func subscribedForButton(t *testing.T, plat *fakePlatform) (*satellite, *fakeHA) {
	t.Helper()
	sat := newSatelliteForTest(t, plat)
	ha := connectHA(t, sat)
	ha.subscribeVoice()
	waitFor(t, "voice subscription", func() bool { return sat.activeClient() != nil })
	subscribeAndReadStates(t, sat, ha)
	return sat, ha
}

func expectEvent(t *testing.T, ha *fakeHA, want string) {
	t.Helper()
	m := nextState(t, ha, msgEvent)
	if uint32(m.uvarint(1)) != actionButtonEntityKey || m.str(2) != want {
		t.Errorf("event key=%#x type=%q, want %#x %q", m.uvarint(1), m.str(2), actionButtonEntityKey, want)
	}
}

func TestShortPressFiresEventAndStartsVoice(t *testing.T) {
	sat, ha := subscribedForButton(t, &fakePlatform{})
	go sat.watchActionButton(bytes.NewReader(pressStream(100*time.Second, 270*time.Millisecond)))
	expectEvent(t, ha, eventPress)
	nextState(t, ha, msgSelectState) // the ring switches to "listening"
	ha.expect(msgVoiceRequest)       // the session a press starts
}

func TestLongPressOnlyFiresEvent(t *testing.T) {
	sat, ha := subscribedForButton(t, &fakePlatform{})
	go sat.watchActionButton(bytes.NewReader(pressStream(100*time.Second, 3450*time.Millisecond)))
	expectEvent(t, ha, eventLongPress)
	ha.send(msgPingRequest, nil)
	ha.expect(msgPingResponse) // no voice request came in between
}

func TestBounceAndStrayReleaseAreIgnored(t *testing.T) {
	sat, ha := subscribedForButton(t, &fakePlatform{})
	stream := inputEventBytes(99*time.Second, evKey, keyHelp, 1) // release without press
	stream = append(stream, pressStream(100*time.Second, 5*time.Millisecond)...)
	stream = append(stream, inputEventBytes(101*time.Second, evKey, 113, 0)...) // another key
	stream = append(stream, inputEventBytes(101*time.Second+time.Second, evKey, 113, 1)...)
	go sat.watchActionButton(bytes.NewReader(stream))
	time.Sleep(50 * time.Millisecond)
	ha.send(msgPingRequest, nil)
	ha.expect(msgPingResponse)
}

func TestPressWhileMutedFiresEventWithoutVoice(t *testing.T) {
	sat, ha := subscribedForButton(t, &fakePlatform{})
	sat.mic.SetMuted(true)
	go sat.watchActionButton(bytes.NewReader(pressStream(100*time.Second, 200*time.Millisecond)))
	expectEvent(t, ha, eventPress)
	ha.send(msgPingRequest, nil)
	ha.expect(msgPingResponse) // no voice request: the microphone is muted
}
