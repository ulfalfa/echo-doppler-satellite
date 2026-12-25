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
	// PlayURL plays an audio file or stream and returns when it has ended.
	PlayURL(ctx context.Context, url string) error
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
	// Stats reads the load, memory, uptime and temperature of the device.
	Stats() (systemStats, error)
}

// echoPlatform drives the Echo's own tools.
type echoPlatform struct {
	pulseServer string
	player      string
	wifiIface   string
}

const (
	pulseSink     = "lab126-sink"
	serviceScript = "/etc/init.d/S96echosat"
)

// PlayURL downloads the answer first: the Echo's mpg123 cannot open https
// URLs, and Home Assistant serves them over https.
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

// systemStats is the health of the device.
type systemStats struct {
	Load1     float32 // processes that wanted a CPU, on average over the last minute
	FreeMB    float32 // memory that programs can use: free plus caches
	UptimeSec float32
	TempC     float32 // of the SoC
}

const socTemperaturePath = "/sys/devices/platform/omap34xx_temp/temp1_input"

func (p echoPlatform) Stats() (systemStats, error) {
	var st systemStats
	read := func(path string, parse func(string) (float32, error), into *float32) error {
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		v, err := parse(string(data))
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		*into = v
		return nil
	}
	for _, r := range []struct {
		path  string
		parse func(string) (float32, error)
		into  *float32
	}{
		{"/proc/loadavg", parseLoadAvg, &st.Load1},
		{"/proc/meminfo", parseFreeMB, &st.FreeMB},
		{"/proc/uptime", parseUptime, &st.UptimeSec},
		{socTemperaturePath, parseTemperature, &st.TempC},
	} {
		if err := read(r.path, r.parse, r.into); err != nil {
			return systemStats{}, err
		}
	}
	return st, nil
}

// parseLoadAvg reads the one-minute load from /proc/loadavg.
func parseLoadAvg(proc string) (float32, error) {
	return firstNumber(proc, 0)
}

// parseUptime reads the seconds since boot from /proc/uptime.
func parseUptime(proc string) (float32, error) {
	return firstNumber(proc, 0)
}

// parseTemperature reads degrees Celsius: the OMAP3 sensor reports whole degrees.
func parseTemperature(sys string) (float32, error) {
	return firstNumber(sys, 0)
}

func firstNumber(text string, field int) (float32, error) {
	f := strings.Fields(text)
	if field >= len(f) {
		return 0, fmt.Errorf("no number in %q", strings.TrimSpace(text))
	}
	v, err := strconv.ParseFloat(f[field], 32)
	if err != nil {
		return 0, fmt.Errorf("%q is not a number", f[field])
	}
	return float32(v), nil
}

// parseFreeMB adds MemFree, Buffers and Cached of /proc/meminfo, in megabytes.
func parseFreeMB(proc string) (float32, error) {
	var kb float64
	found := 0
	for _, line := range strings.Split(proc, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		switch f[0] {
		case "MemFree:", "Buffers:", "Cached:":
			v, err := strconv.ParseFloat(f[1], 64)
			if err != nil {
				return 0, fmt.Errorf("%s %q is not a number", f[0], f[1])
			}
			kb += v
			found++
		}
	}
	if found != 3 {
		return 0, fmt.Errorf("meminfo lacks MemFree, Buffers or Cached")
	}
	return float32(kb / 1024), nil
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

// StopLEDDaemon ends the Echo's own LED daemon, which keeps writing to the
// ring and would paint over everything echosat shows. Not running is fine.
// It is killed hard: told to end gently it starts an animation on the chips
// that would go on without it.
func (p echoPlatform) StopLEDDaemon() error {
	out, err := exec.Command("killall", "-9", "ledd").CombinedOutput()
	if err != nil && !strings.Contains(string(out), "no process") {
		return fmt.Errorf("stop ledd: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
