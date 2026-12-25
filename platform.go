package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const (
	maxAnswerBytes = 16 << 20
	downloadTimout = 30 * time.Second
)

// platform is everything the satellite needs from the device it runs on.
type platform interface {
	// SetLED selects a pattern of the LED ring daemon.
	SetLED(pattern string) error
	// PlayURL plays an audio file or stream and returns when it has ended.
	PlayURL(ctx context.Context, url string) error
	// PauseMusic pauses MPD if it is playing and returns a function that resumes it.
	PauseMusic() (resume func())
	// LEDPatterns lists the patterns SetLED accepts.
	LEDPatterns() ([]string, error)
	// LED returns the pattern currently shown.
	LED() (string, error)
	// SetMicMute mutes or unmutes the microphones in the DSP.
	SetMicMute(muted bool) error
	// MuteButton reports whether the mute button on the device is active.
	MuteButton() (bool, error)
	// Volume returns the playback volume in percent.
	Volume() (int, error)
	SetVolume(percent int) error
	// WifiSignal returns the signal strength in dBm.
	WifiSignal() (int, error)
	// RestartService restarts the satellite services, RestartDevice reboots the device.
	RestartService() error
	RestartDevice() error
	// SetClock sets the system clock; the Echo has no battery-backed clock.
	SetClock(t time.Time) error
}

// echoPlatform drives the Echo's own tools.
type echoPlatform struct {
	pulseServer string
	mpdPassword string
	player      string
	wifiIface   string
}

const (
	pulseSink     = "lab126-sink"
	serviceScript = "/etc/init.d/S96echosat"
)

func (p echoPlatform) SetLED(pattern string) error {
	return lipcSet("com.doppler.ledd", "Pattern", pattern)
}

// PlayURL downloads the answer first: the Echo's mpg123 cannot open https
// URLs, and Home Assistant serves them over https.
const ledPatternDir = "/usr/local/etc/ledd"

// LEDPatterns lists the animations of the ring daemon; names starting with an
// underscore are internal to the daemon and left out.
func (p echoPlatform) LEDPatterns() ([]string, error) {
	entries, err := os.ReadDir(ledPatternDir)
	if err != nil {
		return nil, fmt.Errorf("list led patterns in %s: %w", ledPatternDir, err)
	}
	var out []string
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".animation")
		if ok && !strings.HasPrefix(name, "_") {
			out = append(out, name)
		}
	}
	return out, nil
}

func (p echoPlatform) LED() (string, error) {
	return lipcGet("com.doppler.ledd", "Pattern")
}

func (p echoPlatform) PlayURL(ctx context.Context, url string) error {
	path, err := downloadToTemp(ctx, url)
	if err != nil {
		return err
	}
	defer os.Remove(path)
	cmd := exec.CommandContext(ctx, p.player, "-q", path)
	cmd.Env = append(os.Environ(), "PULSE_SERVER="+p.pulseServer)
	out, err := cmd.CombinedOutput()
	// mpg123 exits with 0 even when it cannot open its input, so its
	// error messages are checked as well.
	if err != nil || strings.Contains(string(out), "error:") {
		return fmt.Errorf("play %s with %s: %v: %s", path, p.player, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (p echoPlatform) SetClock(t time.Time) error {
	out, err := exec.Command("date", "-u", "-s", "@"+strconv.FormatInt(t.Unix(), 10)).CombinedOutput()
	if err != nil {
		return fmt.Errorf("set clock: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// downloadToTemp fetches url into a temporary file and returns its path.
func downloadToTemp(ctx context.Context, url string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, downloadTimout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("build request for %s: %w", url, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("download %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download %s: status %s", url, resp.Status)
	}
	f, err := os.CreateTemp("", "echosat-*.mp3")
	if err != nil {
		return "", fmt.Errorf("create temp file: %w", err)
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, maxAnswerBytes+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > maxAnswerBytes {
		err = fmt.Errorf("answer larger than %d bytes", maxAnswerBytes)
	}
	if err == nil && n == 0 {
		err = fmt.Errorf("empty answer")
	}
	if err != nil {
		os.Remove(f.Name())
		return "", fmt.Errorf("download %s: %w", url, err)
	}
	return f.Name(), nil
}

func (p echoPlatform) PauseMusic() func() {
	status, err := exec.Command("mpc", "-P", p.mpdPassword, "status").Output()
	if err != nil || !strings.Contains(string(status), "[playing]") {
		return func() {}
	}
	if err := exec.Command("mpc", "-P", p.mpdPassword, "pause").Run(); err != nil {
		return func() {}
	}
	return func() { _ = exec.Command("mpc", "-P", p.mpdPassword, "play").Run() }
}

func (p echoPlatform) pactl(args ...string) ([]byte, error) {
	cmd := exec.Command("pactl", args...)
	cmd.Env = append(os.Environ(), "PULSE_SERVER="+p.pulseServer)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("pactl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// Volume is the device volume that the volume ring changes (audiod's
// MainVolume, 0..100). It multiplies with the PulseAudio sink volume, which
// NormalizeSink keeps at 100 %.
func (p echoPlatform) Volume() (int, error) {
	out, err := lipcGet("com.doppler.audiod", "MainVolume")
	if err != nil {
		return 0, err
	}
	v, err := strconv.Atoi(out)
	if err != nil {
		return 0, fmt.Errorf("parse main volume %q: %w", out, err)
	}
	return v, nil
}

func (p echoPlatform) SetVolume(percent int) error {
	return lipcSet("com.doppler.audiod", "MainVolume", strconv.Itoa(percent))
}

// NormalizeSink sets the PulseAudio sink to full volume, so that the device
// volume is the only attenuation.
func (p echoPlatform) NormalizeSink() error {
	_, err := p.pactl("set-sink-volume", pulseSink, "100%")
	return err
}

func (p echoPlatform) WifiSignal() (int, error) {
	data, err := os.ReadFile("/proc/net/wireless")
	if err != nil {
		return 0, fmt.Errorf("read wireless status: %w", err)
	}
	return parseWifiLevel(string(data), p.wifiIface)
}

// parseWifiLevel reads the signal level in dBm of iface from /proc/net/wireless.
func parseWifiLevel(proc, iface string) (int, error) {
	for _, line := range strings.Split(proc, "\n") {
		fields := strings.Fields(line)
		// iface: status link level noise ...
		if len(fields) < 4 || fields[0] != iface+":" {
			continue
		}
		level, err := strconv.ParseFloat(strings.TrimSuffix(fields[3], "."), 64)
		if err != nil {
			return 0, fmt.Errorf("parse signal level %q: %w", fields[3], err)
		}
		return int(level), nil
	}
	return 0, fmt.Errorf("interface %s not found in wireless status", iface)
}

// RestartService runs the init script in the background: it stops this very
// process, so it must not be waited for.
func (p echoPlatform) RestartService() error {
	return detached(serviceScript + " restart")
}

func (p echoPlatform) RestartDevice() error {
	return detached("sleep 2; reboot")
}

func detached(script string) error {
	if out, err := exec.Command("sh", "-c", "("+script+") > /dev/null 2>&1 &").CombinedOutput(); err != nil {
		return fmt.Errorf("start %q: %w: %s", script, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// SetMicMute drives the DSP's microphone mute, which also releases a mute
// started by the button on the device (its LED stays as it is).
func (p echoPlatform) SetMicMute(muted bool) error {
	v := "0"
	if muted {
		v = "1"
	}
	return lipcSet("com.doppler.audio", "DSP_mics_mute", v)
}

func (p echoPlatform) MuteButton() (bool, error) {
	out, err := lipcGet("com.doppler.buttond", "muteState")
	if err != nil {
		return false, err
	}
	return parseMuteState(out)
}

// parseMuteState reads buttond's muteState: the Echo reports 7 while the
// microphones are on and 6 while the mute button is active, so bit 0 clear
// means muted.
func parseMuteState(out string) (bool, error) {
	v, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		return false, fmt.Errorf("parse mute state %q: %w", strings.TrimSpace(out), err)
	}
	return v&1 == 0, nil
}

// lipcGet and lipcSet access the properties of the Echo's own services.
func lipcGet(service, property string) (string, error) {
	out, err := exec.Command("/usr/local/bin/lipc-get-prop", service, property).Output()
	if err != nil {
		return "", fmt.Errorf("read %s %s: %w", service, property, err)
	}
	return strings.TrimSpace(string(out)), nil
}

func lipcSet(service, property, value string) error {
	if out, err := exec.Command("/usr/local/bin/lipc-set-prop", service, property, value).CombinedOutput(); err != nil {
		return fmt.Errorf("set %s %s to %q: %w: %s", service, property, value, err, strings.TrimSpace(string(out)))
	}
	return nil
}
