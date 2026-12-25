package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	sinkLatencyMS        = 200     // buffer of the paplay stream
	sendspinOutputLeadUS = 800_000 // from writing a frame to hearing it: the sink of the Echo adds about 630 ms
	version              = "0.4.0"
	maxActiveWakeWords   = 2 // the two wake word selects of Home Assistant
	sensorInterval       = 10 * time.Second
	deviceInterval       = time.Second
	logFileMax           = 256 << 10 // per log file; with the old one the history is twice this
)

func main() {
	apiAddr := flag.String("api", ":6053", "address of the ESPHome API server")
	wakeAddr := flag.String("wake", "127.0.0.1:1338", "address on which the wake word detectors report wake-ups")
	name := flag.String("name", "echo-satellite", "device name announced to Home Assistant")
	friendly := flag.String("friendly-name", "Echo Satellite", "friendly name shown in Home Assistant")
	iface := flag.String("iface", "wlan0", "network interface whose MAC address identifies the device")
	pulse := flag.String("pulse", "unix:/var/run/pulse/native", "PulseAudio server for playback")
	player := flag.String("player", "mpg123", "program that plays a URL")
	ringGlob := flag.String("ring", "/sys/bus/i2c/devices/2-003[2-5]/all_leds", "files of the four LED chips of the ring")
	patternDir := flag.String("ring-patterns", "/usr/local/etc/ledd", "directory with the ring patterns (NAME.animation)")
	sendspinAddr := flag.String("sendspin", "", "address of the Sendspin client endpoint, e.g. :8928; empty disables it")
	sendspinStorePath := flag.String("sendspin-store", "/var/lib/echosat/sendspin.json", "file with the pairing PSK and the pairing records")
	sendspinUnpaired := flag.Bool("sendspin-unpaired", false, "let a server play without pairing, once its operator has approved the player there")
	printToken := flag.Bool("sendspin-token", false, "print the pairing token for the server's operator and exit")
	sendspinKey := flag.String("sendspin-key", "/var/lib/echosat/sendspin.key", "file with the Sendspin identity (a Curve25519 private key)")
	micPath := flag.String("mic", "/tmp/spy", "FIFO with 16 kHz mono s16 microphone audio")
	detector := flag.String("detector", "", "wake word detector program, started as: program model cutoff host port id")
	modelDir := flag.String("wake-word-dir", "", "directory with the wake word models (NAME.tflite and NAME.json)")
	defaultWakeWords := flag.String("default-wake-words", "", "comma separated ids of the wake words that are active until Home Assistant chooses others")
	buttonDevice := flag.String("button-device", "/dev/input/event0", "input device of the action button; empty disables it")
	statePath := flag.String("state", "", "file that keeps microphone mute, wake word cutoff and volume across restarts")
	logPath := flag.String("log-file", "", "log file that is rotated when it is full; empty logs to standard error")
	flag.Parse()
	if *printToken {
		if err := showPairingToken(*sendspinKey, *sendspinStorePath); err != nil {
			log.Fatalf("pairing token: %v", err)
		}
		return
	}
	if *statePath == "" {
		log.Fatal("flag -state is required: name the file that keeps the settings across restarts")
	}
	if *detector == "" || *modelDir == "" || *defaultWakeWords == "" {
		log.Fatal("flags -detector, -wake-word-dir and -default-wake-words are required")
	}

	var logOut io.Writer = os.Stderr
	if *logPath != "" {
		rl, err := openRotatingLog(*logPath, logFileMax)
		if err != nil {
			log.Fatalf("%v: check the directory of -log-file", err)
		}
		logOut = rl
	}
	logger := log.New(logOut, "echosat ", log.LstdFlags)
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
	plat := echoPlatform{pulseServer: *pulse, player: *player, wifiIface: *iface}
	saved, err := loadState(*statePath)
	if err != nil {
		logger.Printf("state not restored, starting with defaults: %v", err)
	}
	if err := plat.NormalizeSink(); err != nil {
		logger.Printf("sink volume not normalized, the device volume is attenuated twice: %v", err)
	}
	host, port, err := net.SplitHostPort(*wakeAddr)
	if err != nil {
		logger.Fatalf("wake address %q: %v", *wakeAddr, err)
	}
	models, err := loadWakeWordModels(*modelDir)
	if err != nil {
		logger.Fatalf("wake word models: %v", err)
	}
	mic := newMicHub(logger)
	dets := newDetectors(logger, mic, models, maxActiveWakeWords, execRunner{binary: *detector, host: host, port: port}.run)
	restoreState(saved, plat, mic, dets, strings.Split(*defaultWakeWords, ","), logger)
	ring, err := openRing(*ringGlob, *patternDir, logger)
	if err != nil {
		logger.Fatalf("ring: %v", err)
	}
	// the Echo's own daemon repaints the ring all the time: it makes way
	if err := plat.StopLEDDaemon(); err != nil {
		logger.Printf("the ring may flicker, the LED daemon is still running: %v", err)
	}
	if err := ring.Takeover(); err != nil {
		logger.Printf("ring: %v", err)
	}
	sat := newSatellite(cfg, plat, mic, dets, ring, newStateStore(*statePath, saved), logger)
	sat.restoreLight(saved.Light)
	if saved.Chimes != nil {
		sat.chimes.enabled.Store(*saved.Chimes)
	}

	apiLn, err := net.Listen("tcp", *apiAddr)
	if err != nil {
		logger.Fatalf("listen api: %v", err)
	}
	wakeLn, err := net.Listen("tcp", *wakeAddr)
	if err != nil {
		logger.Fatalf("listen wake: %v", err)
	}
	logger.Printf("api on %s, wake-ups on %s, device %s (%s), %d wake word models", *apiAddr, *wakeAddr, cfg.name, cfg.macAddress, len(models))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go mic.serveMic(ctx, *micPath)
	dets.Start(ctx)
	go ring.Run(ctx)

	errc := make(chan error, 3)
	if *sendspinAddr != "" {
		identity, err := loadIdentity(*sendspinKey)
		if err != nil {
			logger.Fatalf("sendspin: %v", err)
		}
		ln, err := net.Listen("tcp", *sendspinAddr)
		if err != nil {
			logger.Fatalf("listen sendspin: %v", err)
		}
		logger.Printf("sendspin client %s on %s", clientID(identity), *sendspinAddr)
		store, err := openSendspinStore(*sendspinStorePath)
		if err != nil {
			logger.Fatalf("sendspin: %v", err)
		}
		player := &sendspinPlayer{log: logger, identity: identity, cfg: cfg, plat: plat, store: store, unpairedAccess: *sendspinUnpaired,
			openSink: openPaplay(*pulse, sinkLatencyMS), outputLeadUS: sendspinOutputLeadUS}
		sat.onVolume = player.volumeChanged
		sat.musicLevel = player.SetMusicLevel
		go func() { errc <- player.serve(ln) }()
	}
	go func() { errc <- sat.serve(apiLn) }()
	go func() { errc <- sat.serveWake(wakeLn) }()
	sat.timers.openSink = openPaplay(*pulse, sinkLatencyMS)
	sat.chimes.openSink = openPaplay(*pulse, sinkLatencyMS)
	go sat.timers.run(ctx)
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

// showPairingToken prints what the operator enters into Music Assistant to
// pair with this player. Anyone who holds it can pair a server with the
// player, so it is shown on request only and not written to the log.
func showPairingToken(keyPath, storePath string) error {
	identity, err := loadIdentity(keyPath)
	if err != nil {
		return err
	}
	store, err := openSendspinStore(storePath)
	if err != nil {
		return err
	}
	fmt.Println(pairingToken(identity.PublicKey().Bytes(), store.PairingPSK()))
	return nil
}

// openRing finds the LED chips and the patterns.
func openRing(glob, patternDir string, logger *log.Logger) (*ringDriver, error) {
	files, err := filepath.Glob(glob)
	if err != nil {
		return nil, fmt.Errorf("find the LED chips with %q: %w", glob, err)
	}
	hw, err := newLP5523Ring(files)
	if err != nil {
		return nil, err
	}
	return newRingDriver(hw, newDirPatterns(patternDir), logger), nil
}

func macAddress(iface string) (string, error) {
	data, err := os.ReadFile("/sys/class/net/" + iface + "/address")
	if err != nil {
		return "", fmt.Errorf("read address of %s: %w", iface, err)
	}
	return strings.ToUpper(strings.TrimSpace(string(data))), nil
}
