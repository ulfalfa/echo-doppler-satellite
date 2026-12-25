package main

import (
	"reflect"
	"testing"
)

func subscribedHA(t *testing.T) (*satellite, *fakePlatform, *fakeHA) {
	t.Helper()
	plat := &fakePlatform{}
	sat := newSatelliteForTest(t, plat)
	return sat, plat, connectHA(t, sat)
}

func TestVoiceConfigurationListsTheWakeWords(t *testing.T) {
	_, _, ha := subscribedHA(t)
	ha.send(msgVoiceConfigRequest, nil)
	payload := ha.expect(msgVoiceConfigResponse)
	fields, err := parseFields(payload)
	if err != nil {
		t.Fatal(err)
	}
	var available [][3]string
	var active []string
	var maxActive uint64
	for _, f := range fields {
		switch f.num {
		case 1:
			w, err := parseFields(f.b)
			if err != nil {
				t.Fatal(err)
			}
			var entry [3]string
			for _, x := range w {
				switch x.num {
				case 1:
					entry[0] = string(x.b)
				case 2:
					entry[1] = string(x.b)
				case 3:
					entry[2] = string(x.b)
				}
			}
			available = append(available, entry)
		case 2:
			active = append(active, string(f.b))
		case 3:
			maxActive = f.u
		}
	}
	if len(available) != 4 || available[1] != [3]string{"hey_jarvis", "Hey Jarvis", "en"} {
		t.Errorf("available = %v", available)
	}
	if !reflect.DeepEqual(active, []string{"hey_jarvis"}) || maxActive != 2 {
		t.Errorf("active = %v, max = %d", active, maxActive)
	}
}

func setWakeWords(ids ...string) *pbWriter {
	var w pbWriter
	for _, id := range ids {
		w.str(1, id)
	}
	return &w
}

func TestSettingWakeWordsAppliesAndSaves(t *testing.T) {
	sat, _, ha := subscribedHA(t)
	ha.send(msgVoiceSetConfig, setWakeWords("alexa", "okay_nabu"))
	ha.send(msgPingRequest, nil)
	ha.expect(msgPingResponse)
	if got := sat.detectors.Active(); !reflect.DeepEqual(got, []string{"alexa", "okay_nabu"}) {
		t.Errorf("active = %v", got)
	}
	st, err := loadState(sat.store.path)
	if err != nil || !reflect.DeepEqual(st.ActiveWakeWords, []string{"alexa", "okay_nabu"}) {
		t.Errorf("saved = %+v, err = %v", st, err)
	}
}

func TestInvalidWakeWordChoiceIsIgnored(t *testing.T) {
	sat, _, ha := subscribedHA(t)
	ha.send(msgVoiceSetConfig, setWakeWords("alexa", "hey_jarvis", "okay_nabu")) // three, only two allowed
	ha.send(msgVoiceSetConfig, setWakeWords("computer"))
	ha.send(msgPingRequest, nil)
	ha.expect(msgPingResponse)
	if got := sat.detectors.Active(); !reflect.DeepEqual(got, []string{"hey_jarvis"}) {
		t.Errorf("active = %v, want it unchanged", got)
	}
	if st, _ := loadState(sat.store.path); st.ActiveWakeWords != nil {
		t.Errorf("an invalid choice was saved: %v", st.ActiveWakeWords)
	}
}

func announceRequest(media, chime string) *pbWriter {
	var w pbWriter
	w.str(1, media)
	w.str(3, chime)
	return &w
}

func TestAnnouncementPlaysChimeAndMessageThenReportsFinished(t *testing.T) {
	_, plat, ha := subscribedHA(t)
	ha.send(msgAnnounceRequest, announceRequest("http://ha/msg.mp3", "http://ha/chime.mp3"))
	m, err := parseMessage(ha.expect(msgVoiceAnnounceFinished))
	if err != nil {
		t.Fatal(err)
	}
	if !m.boolean(1) {
		t.Error("announcement finished: success = false")
	}
	played := plat.playedURLs()
	if !reflect.DeepEqual(played, []string{"http://ha/chime.mp3", "http://ha/msg.mp3"}) {
		t.Errorf("played = %v, want chime then message", played)
	}
}

func TestAnnouncementWithoutMediaFails(t *testing.T) {
	_, plat, ha := subscribedHA(t)
	ha.send(msgAnnounceRequest, announceRequest("", ""))
	m, err := parseMessage(ha.expect(msgVoiceAnnounceFinished))
	if err != nil {
		t.Fatal(err)
	}
	if m.boolean(1) {
		t.Error("an announcement without media must report failure")
	}
	if played := plat.playedURLs(); len(played) != 0 {
		t.Errorf("played = %v, want nothing", played)
	}
}

func TestAnnouncementThatStartsAConversationListensAfterwards(t *testing.T) {
	sat, _, ha := subscribedHA(t)
	ha.subscribeVoice()
	waitFor(t, "subscription", func() bool { return sat.activeClient() != nil })
	req := announceRequest("http://ha/question.mp3", "")
	req.boolean(4, true) // start_conversation
	ha.send(msgAnnounceRequest, req)
	if _, err := parseMessage(ha.expect(msgVoiceAnnounceFinished)); err != nil {
		t.Fatal(err)
	}
	m, err := parseMessage(ha.expect(msgVoiceRequest))
	if err != nil {
		t.Fatal(err)
	}
	if !m.boolean(1) {
		t.Error("voice request after the question: start = false")
	}
}
