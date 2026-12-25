package main

import (
	"reflect"
	"testing"
)

func lightCommandFrame(fill func(*pbWriter)) *pbWriter {
	var w pbWriter
	w.fixed32(1, lightEntityKey)
	fill(&w)
	return &w
}

func baseContent(sat *satellite) ringContent {
	c, _ := sat.light.claim.get()
	return c
}

func TestLightIsListedAsAnRGBLightWithEffects(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	ha := connectHA(t, sat)
	ha.send(msgListEntitiesRequest, nil)
	payload := ha.expect(msgListEntitiesLight)
	fields, err := parseFields(payload)
	if err != nil {
		t.Fatal(err)
	}
	var effects []string
	var modes []uint64
	icon, fieldFive := "", false
	for _, f := range fields {
		switch f.num {
		case 5:
			fieldFive = true
		case 11:
			effects = append(effects, string(f.b))
		case 12:
			modes = append(modes, f.u)
		case 14:
			icon = string(f.b)
		}
	}
	if fieldFive {
		t.Error("field 5 of a light is a flag, not the icon: it must not be written")
	}
	if icon != "mdi:led-strip-variant" {
		t.Errorf("icon = %q (field 14)", icon)
	}
	if !reflect.DeepEqual(modes, []uint64{colorModeRGB}) {
		t.Errorf("color modes = %v, want RGB only", modes)
	}
	if !reflect.DeepEqual(effects, []string{noEffect, "zzz_comets", "zzz_rainbow"}) {
		t.Errorf("effects = %v, want None and the zzz_ patterns", effects)
	}
	ha.expect(msgListEntitiesSelect)
}

func TestLightCommandShowsTheColorOnTheRing(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	ha := connectHA(t, sat)
	subscribeAndReadStates(t, sat, ha)

	// Home Assistant splits orange (255, 128, 0) at 50 % into a normalized color,
	// the color brightness and the master brightness
	ha.send(msgLightCommand, lightCommandFrame(func(w *pbWriter) {
		w.boolean(2, true)
		w.boolean(3, true)
		w.boolean(6, true)
		w.float32(7, 1)
		w.float32(8, 128.0/255)
		w.float32(9, 0)
		w.boolean(20, true)
		w.float32(21, 1)
		w.boolean(4, true)
		w.float32(5, 0.5)
	}))
	st := nextState(t, ha, msgLightState)
	if !st.boolean(2) || st.float32(3) != 0.5 || st.float32(4) != 1 {
		t.Errorf("state: on=%v brightness=%v red=%v", st.boolean(2), st.float32(3), st.float32(4))
	}
	c := baseContent(sat)
	if !c.hasSolid || c.solid != (Color{128, 64, 0}) {
		t.Errorf("ring content = %+v, want solid {128 64 0}", c)
	}
}

func TestLightOffClearsTheRingAndKeepsTheColor(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	if err := sat.applyLight(lightCommand{hasState: true, state: true, hasRGB: true, red: 0, green: 0, blue: 1}); err != nil {
		t.Fatal(err)
	}
	if err := sat.applyLight(lightCommand{hasState: true, state: false}); err != nil {
		t.Fatal(err)
	}
	if !baseContent(sat).empty() {
		t.Error("an off light must hand the ring back")
	}
	if err := sat.applyLight(lightCommand{hasState: true, state: true}); err != nil {
		t.Fatal(err)
	}
	if c := baseContent(sat); !c.hasSolid || c.solid != (Color{0, 0, 255}) {
		t.Errorf("turned on again: %+v, want the blue it had", c)
	}
}

func TestEffectsReplaceColorsAndColorsReplaceEffects(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	if err := sat.applyLight(lightCommand{hasState: true, state: true, hasEffect: true, effect: "zzz_rainbow", hasBrightness: true, brightness: 0.5}); err != nil {
		t.Fatal(err)
	}
	if c := baseContent(sat); c.pattern != "zzz_rainbow" || c.scale != 0.5 {
		t.Errorf("content = %+v, want the rainbow at half brightness", c)
	}
	if err := sat.applyLight(lightCommand{hasBrightness: true, brightness: 0.8}); err != nil {
		t.Fatal(err)
	}
	if c := baseContent(sat); c.pattern != "zzz_rainbow" || c.scale != 0.8 {
		t.Errorf("a brightness change must keep the effect: %+v", c)
	}
	if err := sat.applyLight(lightCommand{hasRGB: true, red: 1, green: 0, blue: 0}); err != nil {
		t.Fatal(err)
	}
	if c := baseContent(sat); c.pattern != "" || !c.hasSolid {
		t.Errorf("choosing a color must replace the effect: %+v", c)
	}
	if err := sat.applyLight(lightCommand{hasEffect: true, effect: noEffect}); err != nil {
		t.Fatal(err)
	}
	if sat.light.State().Effect != "" {
		t.Error("the effect None means no effect")
	}
}

func TestUnknownEffectIsRefused(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	ha := connectHA(t, sat)
	ha.send(msgLightCommand, lightCommandFrame(func(w *pbWriter) {
		w.boolean(2, true)
		w.boolean(3, true)
		w.boolean(18, true)
		w.str(19, "rm -rf")
	}))
	ha.send(msgPingRequest, nil)
	ha.expect(msgPingResponse)
	if st := sat.light.State(); st.On || st.Effect != "" {
		t.Errorf("a refused command changed the light: %+v", st)
	}
}

func TestLightIsSavedAndRestored(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	if err := sat.applyLight(lightCommand{hasState: true, state: true, hasEffect: true, effect: "zzz_comets", hasBrightness: true, brightness: 0.6}); err != nil {
		t.Fatal(err)
	}
	saved, err := loadState(sat.store.path)
	if err != nil || saved.Light == nil || !saved.Light.On || saved.Light.Effect != "zzz_comets" || saved.Light.Brightness != 0.6 {
		t.Fatalf("saved = %+v, err = %v", saved.Light, err)
	}

	other := newSatelliteForTest(t, &fakePlatform{})
	other.restoreLight(saved.Light)
	if c := baseContent(other); c.pattern != "zzz_comets" || c.scale != 0.6 {
		t.Errorf("restored content = %+v", c)
	}
	other.restoreLight(nil) // nothing saved: the light stays as it is
	if baseContent(other).empty() {
		t.Error("restoring nothing must not touch the light")
	}
}

func TestVoiceSessionSitsOnTopOfTheLight(t *testing.T) {
	sat := newSatelliteForTest(t, &fakePlatform{})
	if err := sat.applyLight(lightCommand{hasState: true, state: true}); err != nil {
		t.Fatal(err)
	}
	sat.setLED("zzz_comets")
	top, _ := sat.ring.top()
	if c, _ := top.get(); top != sat.session || c.pattern != "zzz_comets" {
		t.Errorf("top = %+v, want the session's comets over the light", c)
	}
	sat.setLED(ledOff)
	top, _ = sat.ring.top()
	if c, _ := top.get(); top != sat.light.claim || !c.hasSolid {
		t.Errorf("top = %+v, want the light back", c)
	}
}
