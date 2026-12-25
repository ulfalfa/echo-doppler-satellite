package main

import (
	"fmt"
	"math"
	"strings"
	"sync"
)

// ESPHome color mode of a light with red, green and blue.
const colorModeRGB = 35

const (
	noEffect     = "None"
	effectPrefix = "zzz_" // the decorative patterns of the Echo are offered as effects
)

// lightState is the light entity: what the ring shows while nothing else
// claims it. The color is normalized so that its largest part is 1, and the
// shown color is that times ColorBrightness times Brightness, as Home
// Assistant splits it.
type lightState struct {
	On              bool    `json:"on"`
	Brightness      float64 `json:"brightness"`
	Red             float64 `json:"red"`
	Green           float64 `json:"green"`
	Blue            float64 `json:"blue"`
	ColorBrightness float64 `json:"color_brightness"`
	Effect          string  `json:"effect,omitempty"`
}

func defaultLightState() lightState {
	return lightState{Brightness: 1, Red: 1, Green: 1, Blue: 1, ColorBrightness: 1}
}

// lightCommand is a LightCommandRequest: only the parts with has set are changed.
type lightCommand struct {
	hasState, state    bool
	hasBrightness      bool
	brightness         float64
	hasRGB             bool
	red, green, blue   float64
	hasColorBrightness bool
	colorBrightness    float64
	hasEffect          bool
	effect             string
}

func parseLightCommand(m pbMessage) lightCommand {
	return lightCommand{
		hasState: m.boolean(2), state: m.boolean(3),
		hasBrightness: m.boolean(4), brightness: float64(m.float32(5)),
		hasRGB: m.boolean(6), red: float64(m.float32(7)), green: float64(m.float32(8)), blue: float64(m.float32(9)),
		hasColorBrightness: m.boolean(20), colorBrightness: float64(m.float32(21)),
		hasEffect: m.boolean(18), effect: m.str(19),
	}
}

// lightController keeps the state and shows it through the base claim of the ring.
type lightController struct {
	claim   *ringClaim
	effects func() ([]string, error) // the names an effect may have

	mu    sync.Mutex
	state lightState
}

func newLightController(claim *ringClaim, effects func() ([]string, error)) *lightController {
	return &lightController{claim: claim, effects: effects, state: defaultLightState()}
}

func (l *lightController) State() lightState {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state
}

// Restore applies a saved state.
func (l *lightController) Restore(st lightState) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.state = st
	l.showLocked()
}

// Apply changes the light and shows the result.
func (l *lightController) Apply(cmd lightCommand) (lightState, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	next := l.state
	if cmd.hasState {
		next.On = cmd.state
	}
	if cmd.hasBrightness {
		next.Brightness = clamp01(cmd.brightness)
	}
	if cmd.hasColorBrightness {
		next.ColorBrightness = clamp01(cmd.colorBrightness)
	}
	if cmd.hasRGB {
		next.Red, next.Green, next.Blue = clamp01(cmd.red), clamp01(cmd.green), clamp01(cmd.blue)
		if !cmd.hasEffect {
			next.Effect = "" // a chosen color replaces a running effect
		}
	}
	if cmd.hasEffect {
		effect, err := l.checkEffect(cmd.effect)
		if err != nil {
			return l.state, err
		}
		next.Effect = effect
	}
	l.state = next
	l.showLocked()
	return next, nil
}

// checkEffect accepts "None" and every pattern of the ring.
func (l *lightController) checkEffect(effect string) (string, error) {
	if effect == "" || effect == noEffect {
		return "", nil
	}
	names, err := l.effects()
	if err != nil {
		return "", err
	}
	if !contains(names, effect) {
		return "", fmt.Errorf("unknown effect %q", effect)
	}
	return effect, nil
}

func (l *lightController) showLocked() {
	st := l.state
	switch {
	case !st.On:
		l.claim.Clear()
	case st.Effect != "":
		l.claim.Show(patternContent(st.Effect, st.Brightness))
	default:
		scale := st.ColorBrightness * st.Brightness
		l.claim.Show(solidContent(Color{toByte(st.Red * scale), toByte(st.Green * scale), toByte(st.Blue * scale)}))
	}
}

func clamp01(v float64) float64 { return math.Max(0, math.Min(1, v)) }

func toByte(v float64) byte { return byte(math.Round(clamp01(v) * 255)) }

// lightEffects are the patterns offered as effects of the light entity.
func lightEffects(names []string) []string {
	out := []string{noEffect}
	for _, n := range names {
		if strings.HasPrefix(n, effectPrefix) {
			out = append(out, n)
		}
	}
	return out
}

// lightEntity is the ring as a light with color, brightness and effects.
type lightEntity struct {
	entityMeta
	light   *lightController
	effects func() ([]string, error)
	apply   func(lightCommand) error // changes the light and keeps the other views of it in step
}

func (e lightEntity) listMessage() (int, *pbWriter, error) {
	names, err := e.effects()
	if err != nil {
		return 0, nil, err
	}
	var w pbWriter
	// a light's icon is field 14: field 5 is something else here
	w.str(1, e.objectID)
	w.fixed32(2, e.key)
	w.str(3, e.name)
	w.uvarint(12, colorModeRGB)
	w.float32(9, 153) // the color temperature range is unused, but must not be zero
	w.float32(10, 500)
	for _, n := range lightEffects(names) {
		w.str(11, n)
	}
	w.str(14, e.icon)
	w.uvarint(15, e.category)
	return msgListEntitiesLight, &w, nil
}

func (e lightEntity) stateMessage() (int, *pbWriter, error) {
	st := e.light.State()
	effect := noEffect
	if names, err := e.effects(); err == nil && st.Effect != "" && contains(lightEffects(names), st.Effect) {
		effect = st.Effect
	}
	var w pbWriter
	w.fixed32(1, e.key)
	w.boolean(2, st.On)
	w.float32(3, float32(st.Brightness))
	w.uvarint(11, colorModeRGB)
	w.float32(10, float32(st.ColorBrightness))
	w.float32(4, float32(st.Red))
	w.float32(5, float32(st.Green))
	w.float32(6, float32(st.Blue))
	w.str(9, effect)
	return msgLightState, &w, nil
}

func (e lightEntity) commandType() int { return msgLightCommand }

func (e lightEntity) command(m pbMessage) error { return e.apply(parseLightCommand(m)) }
