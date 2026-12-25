package main

import "testing"

func TestHandshake(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	ha := connectHA(t, sat)

	var hello pbWriter
	hello.str(1, "Home Assistant")
	hello.uvarint(2, 1)
	hello.uvarint(3, 10)
	ha.send(msgHelloRequest, &hello)
	m, err := parseMessage(ha.expect(msgHelloResponse))
	if err != nil {
		t.Fatal(err)
	}
	if m.str(4) != "echo-test" || m.uvarint(1) != apiVersionMajor || m.uvarint(2) != apiVersionMinor {
		t.Errorf("hello response: name=%q version=%d.%d", m.str(4), m.uvarint(1), m.uvarint(2))
	}

	ha.send(msgDeviceInfoRequest, nil)
	info, err := parseMessage(ha.expect(msgDeviceInfoResponse))
	if err != nil {
		t.Fatal(err)
	}
	if info.str(2) != "echo-test" || info.str(3) != "AA:BB:CC:DD:EE:FF" || info.str(13) != "Echo Test" {
		t.Errorf("device info: name=%q mac=%q friendly=%q", info.str(2), info.str(3), info.str(13))
	}
	if got := info.uvarint(17); got != featureVoiceAssistant|featureAPIAudio|featureTimers|featureAnnounce|featureStartConversation {
		t.Errorf("voice feature flags = %d, want %d", got, featureVoiceAssistant|featureAPIAudio|featureTimers|featureAnnounce|featureStartConversation)
	}

	ha.send(msgListEntitiesRequest, nil)
	for i := 0; i < len(sat.entities); i++ {
		<-ha.frames
	}
	ha.expect(msgListEntitiesDone)
	ha.send(msgPingRequest, nil)
	ha.expect(msgPingResponse)
	ha.send(msgAuthRequest, nil)
	ha.expect(msgAuthResponse)
	ha.send(msgSubscribeLogs, nil) // no reply expected
	ha.send(msgPingRequest, nil)
	ha.expect(msgPingResponse)
}

func TestSubscribeRequiresAPIAudio(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	ha := connectHA(t, sat)

	var udp pbWriter
	udp.boolean(1, true) // flags 0: Home Assistant would want UDP audio
	ha.send(msgSubscribeVoice, &udp)
	ha.send(msgPingRequest, nil)
	ha.expect(msgPingResponse)
	if sat.activeClient() != nil {
		t.Error("a UDP-audio subscription must not become active")
	}

	ha.subscribeVoice()
	waitFor(t, "subscription", func() bool { return sat.activeClient() != nil })
}

func TestUnsubscribeAndDisconnect(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	ha := connectHA(t, sat)
	ha.subscribeVoice()
	waitFor(t, "subscription", func() bool { return sat.activeClient() != nil })

	var off pbWriter
	off.uvarint(2, subscribeAPIAudio) // subscribe=false
	ha.send(msgSubscribeVoice, &off)
	waitFor(t, "unsubscription", func() bool { return sat.activeClient() == nil })

	ha.subscribeVoice()
	waitFor(t, "second subscription", func() bool { return sat.activeClient() != nil })
	ha.send(msgDisconnectRequest, nil)
	ha.expect(msgDisconnectResponse)
	waitFor(t, "cleanup after disconnect", func() bool { return sat.activeClient() == nil })
}

func TestEncryptedClientIsDropped(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	ha := connectHA(t, sat)
	if _, err := ha.conn.Write([]byte{1, 0, 0}); err != nil {
		t.Fatal(err)
	}
	select {
	case _, ok := <-ha.frames:
		if ok {
			t.Error("expected the connection to be closed")
		}
	case <-timeAfter():
		t.Error("connection not closed after an encrypted preamble")
	}
}
