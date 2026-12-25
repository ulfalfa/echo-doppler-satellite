# echo-doppler-satellite

A local voice assistant for the **Amazon Echo (1st generation, "doppler")**.
It turns the speaker into a [Home Assistant](https://www.home-assistant.io/)
voice satellite with an on-device wake word, a
[Music Assistant](https://music-assistant.io/) player, and a kitchen timer,
without constant network traffic: the device listens locally and talks to
Home Assistant only after the wake word.

It runs on top of the open [echoroot](https://github.com/AndreRH/echoroot)
userland, which replaces the Amazon software. This project is not part of
echoroot and not affiliated with Amazon.

The satellite is one Go program, `echosat`, plus a small C++ wake word
detector, `mww-detect`.

## What it does

- **Voice satellite.** Speaks the ESPHome native API, so Home Assistant adds
  it with the ESPHome integration. Sends the microphone audio to your Assist
  pipeline after the wake word and plays the spoken answer.
- **Local wake word.** [microWakeWord](https://github.com/esphome/micro-wake-word)
  models (Hey Jarvis, Okay Nabu, Alexa, Hey Mycroft) run on the device with
  about 2 % of one core. Two can be active at once; you choose them with the
  two wake word selects in Home Assistant.
- **Conversations.** Home Assistant can ask a follow-up question and the
  device listens again without the wake word; Home Assistant can start a
  conversation (`assist_satellite.start_conversation`); a wake word during an
  answer interrupts it; the action button stops a running session.
- **Music Assistant player.** A [Sendspin](https://github.com/Sendspin/spec)
  client with encrypted, paired connections (Noise KKpsk2), clock
  synchronisation for multi-room, volume and mute. Music is ducked while the
  device listens or speaks.
- **Timers.** Voice timers from Home Assistant (`timer_list` entity) show as
  a shrinking orange arc on the LED ring and ring an alarm when they run out.
  A button press, or the next wake word, stops the alarm.
- **LED ring as a light.** The ring is a normal Home Assistant light with
  colour, brightness and 15 effects. The software drives the four LP5523
  chips itself; the stock `ledd` is stopped while `echosat` runs and comes
  back when it stops.
- **Chimes.** Short sounds for the wake word and for mute and unmute (switch
  `Chimes`).
- **Announcements** from Home Assistant, with an optional chime first.
- **Diagnostics.** Wi-Fi signal, system load, free memory, uptime, SoC
  temperature, microphone peak level, a counter of wake-ups (to spot false
  alarms), and the last text heard and answered (disabled by default in Home
  Assistant because it is private speech).
- **Stays up.** A supervisor restarts `echosat` after a crash, the log
  survives reboots, and settings persist.

### Entities in Home Assistant

| Entity | Purpose |
|---|---|
| Assist satellite, Timer | voice, announcements, timers |
| Ring (light) | colour, brightness, effects |
| Mic Mute (switch) | in sync with the hardware mute button |
| Volume (number) | same volume as the device's volume ring |
| Mic Gain, Wake Word Cutoff (numbers) | tuning |
| Chimes (switch) | sounds on or off |
| Action Button (event) | `press`, `long_press` |
| Restart Echosat, Restart Echo (buttons) | maintenance |
| Wi-Fi Signal, System Load, Free Memory, Uptime, Temperature, Mic Peak, Wake-ups | diagnostics |
| Last Heard, Last Answer | text sensors, off until you enable them |

## Requirements

- An Amazon Echo (1st generation) running **echoroot** from its eMMC.
- Home Assistant with the ESPHome integration and an Assist pipeline.
  Optional: Music Assistant 2.x for the player.
- On your computer, to install: `ssh`, `curl`, [Go](https://go.dev/dl/) (the
  script selects Go 1.23.12 itself). To build the detector: `git`, Docker, and
  an **arm64** host (Apple silicon, for example), because the build scripts
  download an arm64 Zig.

## Install

```sh
deploy/install.sh ECHO_ADDRESS
```

The script builds `echosat` and `mww-detect`, downloads the four wake word
models (pinned to a commit of `esphome/micro-wake-word-models`), copies
everything to the Echo over SSH as `root`, disables the image's MPD service,
and starts the satellite. Run it again to update; settings and the Music
Assistant pairing stay. Use `ECHO_SSH_OPTIONS="-i KEY"` for extra SSH options,
`--skip-build` to install what is already built, and `--rebuild-detector` to
build the detector again. The first detector build compiles tflite-micro and
takes a while.

Then, in Home Assistant, the device appears as `echo-satellite`: add it with
the ESPHome integration. It listens on port 6053 and announces itself with
mDNS, so give the Echo a fixed address in your router to keep it findable.

### Music Assistant

The first time, the player needs a pairing token:

```sh
ssh root@ECHO_ADDRESS /usr/local/bin/echosat -sendspin-token
```

Music Assistant discovers the player through mDNS and asks for the token.
The token is a credential: do not post it.

## Files on the Echo

| Path | What |
|---|---|
| `/usr/local/bin/echosat`, `echosat-supervise`, `mww-detect` | programs |
| `/usr/local/share/mww/` | wake word models |
| `/etc/init.d/S96echosat` | start and stop; `restart` also works |
| `/etc/avahi/services/` | mDNS announcements for ESPHome and Sendspin |
| `/var/lib/echosat/` | settings, pairing keys, `echosat.log` (rotated), `crash.log` |

## Build and test by hand

```sh
go test -race ./...
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 GOTOOLCHAIN=go1.23.12 \
  go build -ldflags "-s -w" -o echosat .
```

The Echo's kernel is 2.6.37, which Go 1.23.12 is the last release to
support. `echosat` uses only the Go standard library. The detector sources
are in `bench/`, and `bench/build-lib.sh` and `bench/compile-bench.sh` build
it in a container.

## Limits

- **The mute button's lamp cannot be controlled.** It is wired to the
  button in hardware (no GPIO or I2C register changes when it lights). When
  you mute from Home Assistant the microphone is off, but the lamp stays dark.
- **No encryption on the ESPHome API.** It is plain text, like an ESPHome
  device without an encryption key, so run it on a network you trust. For
  the same reason, and because the message is not implemented, Home Assistant
  cannot hand the Sendspin pairing token to Music Assistant on its own; you
  enter it once.
- **Timers** started before a restart of the Echo are not shown afterwards.
  Home Assistant keeps them and only sends changes.
- The sound output has about 0.6 s of built-in delay, so chimes come a little
  after the event, and music ducking takes about a second to take effect.

## Licence and credits

MIT, see [LICENSE](LICENSE). The wake word models are not part of this
repository; they come from
[esphome/micro-wake-word-models](https://github.com/esphome/micro-wake-word-models)
(Apache-2.0) and are downloaded by the installer. `mww-detect` links
[tflite-micro](https://github.com/tensorflow/tflite-micro) and the TensorFlow
micro frontend (Apache-2.0). The Echo software is
[echoroot](https://github.com/AndreRH/echoroot) by AndreRH.
