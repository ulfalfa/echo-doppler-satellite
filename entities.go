package main

import (
	"context"
	"log"
	"math"
	"time"
)

// Keys identify the entities towards Home Assistant. They are arbitrary but
// must never change, or Home Assistant creates new entities.
const (
	ledEntityKey            uint32 = 0x4c454401
	micMuteEntityKey        uint32 = 0x4c454402
	volumeEntityKey         uint32 = 0x4c454403
	wifiSignalEntityKey     uint32 = 0x4c454404
	wakeCutoffEntityKey     uint32 = 0x4c454405
	restartServiceEntityKey uint32 = 0x4c454406
	restartDeviceEntityKey  uint32 = 0x4c454407
	actionButtonEntityKey   uint32 = 0x4c454408
	lightEntityKey          uint32 = 0x4c454409
)

const (
	wakeCutoffMin = 0.90
	wakeCutoffMax = 0.99
)

// buildEntities lists what the satellite offers to Home Assistant.
func (s *satellite) buildEntities() []entity {
	return []entity{
		lightEntity{
			entityMeta: entityMeta{key: lightEntityKey, objectID: "ring", name: "Ring", icon: "mdi:led-strip-variant"},
			light:      s.light,
			effects:    s.ring.Patterns,
			apply:      s.applyLight,
		},
		selectEntity{
			entityMeta: entityMeta{key: ledEntityKey, objectID: "led_pattern", name: "LED Pattern", icon: "mdi:led-strip-variant"},
			options:    s.ledOptions,
			get:        s.ledChoice,
			set:        s.setLEDChoice,
		},
		switchEntity{
			entityMeta: entityMeta{key: micMuteEntityKey, objectID: "mic_mute", name: "Mic Mute", icon: "mdi:microphone-off"},
			get:        s.mic.Muted,
			set: func(mute bool) error {
				s.remember(func(st *persistedState) { st.MicMuted = mute })
				s.log.Printf("microphone muted: %v", mute)
				return s.setMicMute(mute)
			},
		},
		numberEntity{
			entityMeta: entityMeta{key: volumeEntityKey, objectID: "volume", name: "Volume", icon: "mdi:volume-high"},
			min:        0, max: 100, step: 1, unit: "%",
			get: func() (float32, error) {
				v, err := s.plat.Volume()
				return float32(v), err
			},
			set: func(v float32) error {
				percent := int(math.Round(float64(v)))
				if err := s.plat.SetVolume(percent); err != nil {
					return err
				}
				s.remember(func(st *persistedState) { st.Volume = &percent })
				return nil
			},
		},
		sensorEntity{
			entityMeta:  entityMeta{key: wifiSignalEntityKey, objectID: "wifi_signal", name: "Wi-Fi Signal", icon: "mdi:wifi", category: categoryDiagnostic},
			unit:        "dBm",
			deviceClass: "signal_strength",
			get: func() (float32, error) {
				v, err := s.plat.WifiSignal()
				return float32(v), err
			},
		},
		numberEntity{
			entityMeta: entityMeta{key: wakeCutoffEntityKey, objectID: "wake_word_cutoff", name: "Wake Word Cutoff", icon: "mdi:tune", category: categoryConfig},
			min:        wakeCutoffMin, max: wakeCutoffMax, step: 0.01,
			get: func() (float32, error) { return float32(s.detectors.Cutoff()), nil },
			set: func(v float32) error {
				cutoff := math.Round(float64(v)*100) / 100
				s.detectors.SetCutoff(cutoff)
				s.remember(func(st *persistedState) { st.WakeCutoff = &cutoff })
				s.log.Printf("wake word cutoff: %.2f", cutoff)
				return nil
			},
		},
		buttonEntity{
			entityMeta:  entityMeta{key: restartServiceEntityKey, objectID: "restart_echosat", name: "Restart Echosat", icon: "mdi:restart", category: categoryDiagnostic},
			deviceClass: "restart",
			press:       s.plat.RestartService,
		},
		buttonEntity{
			entityMeta:  entityMeta{key: restartDeviceEntityKey, objectID: "restart_echo", name: "Restart Echo", icon: "mdi:restart-alert", category: categoryDiagnostic},
			deviceClass: "restart",
			press:       s.plat.RestartDevice,
		},
		eventEntity{
			entityMeta:  entityMeta{key: actionButtonEntityKey, objectID: "action_button", name: "Action Button", icon: "mdi:gesture-tap-button"},
			deviceClass: "button",
			eventTypes:  []string{eventPress, eventLongPress},
		},
	}
}

// Choices of the LED pattern select that are not patterns: the light is off,
// or shows its plain color.
const (
	ledChoiceOff   = "off"
	ledChoiceColor = "color"
)

func (s *satellite) ledOptions() ([]string, error) {
	names, err := s.ring.Patterns()
	if err != nil {
		return nil, err
	}
	options := []string{ledChoiceOff, ledChoiceColor}
	for _, n := range names {
		if n != ledChoiceOff {
			options = append(options, n)
		}
	}
	return options, nil
}

// ledChoice is the select's view of the light.
func (s *satellite) ledChoice() (string, error) {
	st := s.light.State()
	switch {
	case !st.On:
		return ledChoiceOff, nil
	case st.Effect != "":
		return st.Effect, nil
	}
	return ledChoiceColor, nil
}

// setLEDChoice turns the light off, to its plain color, or to a pattern.
func (s *satellite) setLEDChoice(choice string) error {
	cmd := lightCommand{hasState: true, state: true, hasEffect: true}
	switch choice {
	case ledChoiceOff:
		cmd = lightCommand{hasState: true}
	case ledChoiceColor:
	default:
		cmd.effect = choice
	}
	return s.applyLight(cmd)
}

// applyLight changes the light, saves it and tells Home Assistant, which
// shows it as the light and as the pattern select.
func (s *satellite) applyLight(cmd lightCommand) error {
	st, err := s.light.Apply(cmd)
	if err != nil {
		return err
	}
	s.remember(func(p *persistedState) { p.Light = &st })
	for _, key := range []uint32{lightEntityKey, ledEntityKey} {
		if e := s.entityByKey(key); e != nil {
			s.publish(e)
		}
	}
	return nil
}

// restoreLight shows a saved light state.
func (s *satellite) restoreLight(st *lightState) {
	if st != nil {
		s.light.Restore(*st)
	}
}

// setLED shows a pattern for a voice session on the ring, or hands the ring
// back to the light with ledOff.
func (s *satellite) setLED(pattern string) {
	if pattern == ledOff {
		s.session.Clear()
		return
	}
	s.session.Show(patternContent(pattern, 1))
}

// pollChanges reads a value every interval and reports the first reading and
// every change to onChange. A read error is logged once per distinct message
// instead of at every interval.
func pollChanges[T comparable](ctx context.Context, interval time.Duration, logger *log.Logger, what string,
	read func() (T, error), onChange func(value T, first bool)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	known := false
	var last T
	var lastErr string
	for {
		v, err := read()
		switch {
		case err != nil:
			if msg := err.Error(); msg != lastErr {
				logger.Printf("%s: %v", what, msg)
				lastErr = msg
			}
		case !known || v != last:
			lastErr = ""
			onChange(v, !known)
			known, last = true, v
		default:
			lastErr = ""
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// setMicMute blocks or releases the microphone in the hub and in the DSP.
// The hub is switched first, so muting works even if the DSP call fails.
func (s *satellite) setMicMute(mute bool) error {
	s.mic.SetMuted(mute)
	return s.plat.SetMicMute(mute)
}

// watchMuteButton follows the mute button on the device. Pressing or
// releasing it sets the entity to match, like switching it in Home Assistant.
func (s *satellite) watchMuteButton(ctx context.Context, interval time.Duration) {
	pollChanges(ctx, interval, s.log, "mute button", s.plat.MuteButton, func(muted, first bool) {
		s.muteButtonChanged(muted, !first)
	})
}

// muteButtonChanged applies a new button state. A button that is already
// active at startup mutes without being saved; later changes are saved.
func (s *satellite) muteButtonChanged(muted, pressed bool) {
	// a released button at startup changes nothing to report
	if !pressed && !muted {
		return
	}
	if err := s.setMicMute(muted); err != nil {
		s.log.Printf("mute button: microphone not muted in the DSP: %v", err)
	}
	if pressed {
		s.remember(func(st *persistedState) { st.MicMuted = muted })
		s.log.Printf("mute button: microphone muted: %v", muted)
	} else {
		s.log.Printf("mute button is active at startup: microphone muted")
	}
	if e := s.entityByKey(micMuteEntityKey); e != nil {
		s.publish(e)
	}
}

// watchVolume follows the volume ring on the device, which changes the same
// volume as the entity.
func (s *satellite) watchVolume(ctx context.Context, interval time.Duration) {
	pollChanges(ctx, interval, s.log, "volume", s.plat.Volume, func(volume int, first bool) {
		if first {
			return // Home Assistant reads the state when it subscribes
		}
		s.remember(func(st *persistedState) { st.Volume = &volume })
		s.log.Printf("volume changed on the device: %d", volume)
		s.showVolume(volume)
		if s.onVolume != nil {
			s.onVolume(volume)
		}
		if e := s.entityByKey(volumeEntityKey); e != nil {
			s.publish(e)
		}
	})
}

const volumeBarDuration = 1500 * time.Millisecond

// volumeBar is the picture of a volume: a white bar that fills the ring from
// position 0 clockwise, with the LED before it always lit as the start. The
// last LED of the bar fades with the fraction, so small steps are visible.
func volumeBar(volume int) ringFrame {
	const barLEDs = ringSegments - 1
	level := float64(min(100, max(0, volume))) / 100 * barLEDs
	var f ringFrame
	for i := 0; i < barLEDs; i++ {
		v := toByte(min(1, max(0, level-float64(i))))
		f[i] = Color{v, v, v}
	}
	f[ringSegments-1] = Color{255, 255, 255}
	return f
}

// showVolume lets the ring answer a change of the volume for a moment.
func (s *satellite) showVolume(volume int) {
	s.notice.ShowFor(frameContent(volumeBar(volume)), volumeBarDuration)
}
