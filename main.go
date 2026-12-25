package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

const (
	version        = "0.2.0"
	sensorInterval = 30 * time.Second
	deviceInterval = time.Second
)

func main() {
	apiAddr := flag.String("api", ":6053", "address of the ESPHome API server")
	wakeAddr := flag.String("wake", "127.0.0.1:1338", "address on which porcupine_send_shm delivers wake-ups")
	name := flag.String("name", "echo-satellite", "device name announced to Home Assistant")
	friendly := flag.String("friendly-name", "Echo Satellite", "friendly name shown in Home Assistant")
	wakeWord := flag.String("wake-word", "jarvis", "wake word phrase reported to Home Assistant")
	iface := flag.String("iface", "wlan0", "network interface whose MAC address identifies the device")
	pulse := flag.String("pulse", "unix:/var/run/pulse/native", "PulseAudio server for playback")
	player := flag.String("player", "mpg123", "program that plays a URL")
	mpdPassword := flag.String("mpd-password", "", "MPD password, used to pause music while answering")
	micPath := flag.String("mic", "/tmp/spy", "FIFO with 16 kHz mono s16 microphone audio")
	detector := flag.String("detector", "", "wake word detector program; it gets the -detector-arg values followed by host and port of the wake listener")
	var detectorArgs stringList
	flag.Var(&detectorArgs, "detector-arg", "argument for the detector program (repeatable)")
	buttonDevice := flag.String("button-device", "/dev/input/event0", "input device of the action button; empty disables it")
	statePath := flag.String("state", "", "file that keeps microphone mute, wake word cutoff and volume across restarts")
	wakeCutoff := flag.Float64("wake-cutoff", 0.97, "initial detection threshold; passed to the detector after the -detector-arg values")
	flag.Parse()
	if *statePath == "" {
		log.Fatal("flag -state is required: name the file that keeps the settings across restarts")
	}
	if *detector == "" {
		log.Fatal("flag -detector is required: name the wake word detector program")
	}

	logger := log.New(os.Stderr, "echosat ", log.LstdFlags)
	mac, err := macAddress(*iface)
	if err != nil {
		logger.Fatalf("mac address: %v", err)
	}
	cfg := deviceConfig{
		name:         *name,
		friendlyName: *friendly,
		macAddress:   mac,
		model:        "Amazon Echo (doppler)",
		version:      "2026.11.0",
		serverInfo:   "echosat " + version,
	}
	plat := echoPlatform{pulseServer: *pulse, mpdPassword: *mpdPassword, player: *player, wifiIface: *iface}
	saved, err := loadState(*statePath)
	if err != nil {
		logger.Printf("state not restored, starting with defaults: %v", err)
	}
	if err := plat.NormalizeSink(); err != nil {
		logger.Printf("sink volume not normalized, the device volume is attenuated twice: %v", err)
	}
	mic := newMicHub(logger, *wakeCutoff)
	restoreState(saved, plat, mic, logger)
	sat := newSatellite(cfg, plat, mic, newStateStore(*statePath, saved), *wakeWord, logger)

	apiLn, err := net.Listen("tcp", *apiAddr)
	if err != nil {
		logger.Fatalf("listen api: %v", err)
	}
	wakeLn, err := net.Listen("tcp", *wakeAddr)
	if err != nil {
		logger.Fatalf("listen wake: %v", err)
	}
	logger.Printf("api on %s, wake-ups on %s, wake word %q, device %s (%s)", *apiAddr, *wakeAddr, *wakeWord, cfg.name, cfg.macAddress)

	host, port, err := net.SplitHostPort(*wakeAddr)
	if err != nil {
		logger.Fatalf("wake address %q: %v", *wakeAddr, err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go mic.serveMic(ctx, *micPath)
	go mic.superviseDetector(ctx, detectorConfig{
		binary: *detector,
		prefix: detectorArgs,
		suffix: []string{host, port},
	})

	errc := make(chan error, 2)
	go func() { errc <- sat.serve(apiLn) }()
	go func() { errc <- sat.serveWake(wakeLn) }()
	go sat.refreshSensors(ctx, sensorInterval)
	go sat.watchMuteButton(ctx, deviceInterval)
	if *buttonDevice != "" {
		if f, err := os.Open(*buttonDevice); err != nil {
			logger.Printf("action button unavailable: %v", err)
		} else {
			go func() {
				<-ctx.Done()
				f.Close() // unblocks the read
			}()
			go sat.watchActionButton(f)
		}
	}
	go sat.watchVolume(ctx, deviceInterval)
	select {
	case err := <-errc:
		stop()
		logger.Fatalf("stopped: %v", err)
	case <-ctx.Done():
		logger.Printf("shutting down")
	}
}

// stringList is a repeatable string flag.
type stringList []string

func (l *stringList) String() string { return strings.Join(*l, " ") }

func (l *stringList) Set(v string) error {
	*l = append(*l, v)
	return nil
}

func macAddress(iface string) (string, error) {
	data, err := os.ReadFile("/sys/class/net/" + iface + "/address")
	if err != nil {
		return "", fmt.Errorf("read address of %s: %w", iface, err)
	}
	return strings.ToUpper(strings.TrimSpace(string(data))), nil
}
