package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Color is the color of one LED of the ring.
type Color struct{ R, G, B byte }

const ringSegments = 12

// ringFrame is one picture of the ring. The index is the position in the
// pattern files of the Echo (and in its former LED daemon).
type ringFrame [ringSegments]Color

// ringWriter puts frames on the ring.
type ringWriter interface {
	WriteFrame(ringFrame) error
}

// ringPositions says where each position of a frame lives: on which of the
// four LP5523 chips and which of its three LEDs. It was read from the daemon
// of the Echo while it played a rainbow, so it is the wiring of the board.
var ringPositions = [ringSegments]struct{ chip, led int }{
	0: {1, 1}, 1: {1, 0}, 2: {3, 2}, 3: {3, 1}, 4: {3, 0}, 5: {0, 2},
	6: {0, 1}, 7: {0, 0}, 8: {2, 2}, 9: {2, 0}, 10: {2, 1}, 11: {1, 2},
}

const (
	ringChips       = 4
	channelsPerChip = 9
	enginesPerChip  = 3
)

// lp5523Ring writes to the all_leds attribute of the four chips. Each takes
// nine decimal values: green and blue of its three LEDs interleaved on
// channels 0-5, then their red on channels 6-8.
type lp5523Ring struct {
	files [ringChips]string

	mu   sync.Mutex
	last [ringChips]string
}

func newLP5523Ring(files []string) (*lp5523Ring, error) {
	if len(files) != ringChips {
		return nil, fmt.Errorf("the ring needs %d all_leds files, found %d: %v", ringChips, len(files), files)
	}
	r := &lp5523Ring{}
	copy(r.files[:], files)
	return r, nil
}

// chipValues is what each chip is given for a frame.
func chipValues(f ringFrame) [ringChips][channelsPerChip]byte {
	var chips [ringChips][channelsPerChip]byte
	for k, c := range f {
		p := ringPositions[k]
		chips[p.chip][2*p.led] = c.G
		chips[p.chip][2*p.led+1] = c.B
		chips[p.chip][6+p.led] = c.R
	}
	return chips
}

func (r *lp5523Ring) WriteFrame(f ringFrame) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, values := range chipValues(f) {
		parts := make([]string, len(values))
		for j, v := range values {
			parts[j] = fmt.Sprint(v)
		}
		text := strings.Join(parts, " ") + "\n"
		if text == r.last[i] {
			continue
		}
		if err := writeSysfs(r.files[i], text); err != nil {
			r.last[i] = "" // what the chip shows is unknown now: write it again next time
			return err
		}
		r.last[i] = text
	}
	return nil
}

// Takeover prepares the chips for being driven from here. Each chip has
// three engines that run animations of their own, which the daemon of the
// Echo starts when it ends (its "restarting" animation) and which then go on
// without it. They are switched off, and the registers they leave behind are
// overwritten for sure by writing a small value and then black.
func (r *lp5523Ring) Takeover() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, file := range r.files {
		dir := filepath.Dir(file)
		for e := 1; e <= enginesPerChip; e++ {
			if err := writeSysfs(filepath.Join(dir, fmt.Sprintf("engine%d_mode", e)), "disabled\n"); err != nil {
				return err
			}
		}
		r.last[i] = ""
	}
	for _, text := range []string{"1 1 1 1 1 1 1 1 1\n", "0 0 0 0 0 0 0 0 0\n"} {
		for i, file := range r.files {
			if err := writeSysfs(file, text); err != nil {
				return err
			}
			r.last[i] = text
		}
	}
	return nil
}

func writeSysfs(path, text string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	_, err = f.WriteString(text)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// scaleFrame dims a frame; scale is 0..1.
func scaleFrame(f ringFrame, scale float64) ringFrame {
	if scale >= 1 {
		return f
	}
	var out ringFrame
	for i, c := range f {
		out[i] = Color{scaleByte(c.R, scale), scaleByte(c.G, scale), scaleByte(c.B, scale)}
	}
	return out
}

func scaleByte(v byte, scale float64) byte {
	if scale <= 0 {
		return 0
	}
	return byte(float64(v)*scale + 0.5)
}
