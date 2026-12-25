#!/bin/bash
#
# Installs the voice satellite on an Echo that runs the echoroot image.
#
# Builds echosat (Go) and mww-detect (C++ in a container), fetches the wake word
# models, and copies everything to the Echo over SSH. It can be run again to
# update: settings and the Music Assistant pairing in /var/lib/echosat stay.
#
# Usage: install.sh [--rebuild-detector] [--skip-build] HOST
#   HOST               address of the Echo; the script logs in as root
#   --rebuild-detector build mww-detect again although bench/detect-arm exists
#   --skip-build       install what is in deploy/build and bench/ without building
#
# Environment: ECHO_SSH_OPTIONS adds options to ssh, for example "-i ~/.ssh/key".
#
# Needs on this machine: ssh, curl, go (the script selects Go 1.23.12) and, for
# mww-detect, git and Docker on an arm64 host (the build scripts fetch arm64 Zig).

set -euo pipefail

# The newest Go that runs on the Echo's kernel 2.6.37
GO_TOOLCHAIN=go1.23.12
# The microWakeWord models, pinned so that a build always gets the same files
MODELS_REPO=esphome/micro-wake-word-models
MODELS_COMMIT=40ff33f57f8fc6ad71a75ef085abbf742495b225
MODELS="okay_nabu hey_jarvis alexa hey_mycroft"

root=$(cd "$(dirname "$0")/.." && pwd)
build="$root/deploy/build"

die() { echo "install.sh: $*" >&2; exit 1; }

usage() {
	sed -n '/^# Usage:/,/^# Needs/p' "$0" | sed '$d; s/^# \{0,1\}//'
	exit 2
}

rebuild_detector=0
skip_build=0
host=""
for arg in "$@"; do
	case "$arg" in
		--rebuild-detector) rebuild_detector=1 ;;
		--skip-build) skip_build=1 ;;
		-h|--help) usage ;;
		-*) die "unknown option $arg; run with --help" ;;
		*) [ -z "$host" ] || die "more than one host given; run with --help"; host=$arg ;;
	esac
done
[ -n "$host" ] || usage

build_echosat() {
	echo "== building echosat"
	mkdir -p "$build"
	(cd "$root" && CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 GOTOOLCHAIN=$GO_TOOLCHAIN \
		go build -ldflags "-s -w" -o "$build/echosat" .) || die "go build failed: check that Go can fetch $GO_TOOLCHAIN"
}

build_detector() {
	if [ -x "$root/bench/detect-arm" ] && [ $rebuild_detector -eq 0 ]; then
		echo "== using the existing bench/detect-arm (--rebuild-detector builds it again)"
		return
	fi
	echo "== building mww-detect (takes a while: tflite-micro is compiled)"
	command -v docker > /dev/null || die "docker is needed to build mww-detect"
	command -v git > /dev/null || die "git is needed to build mww-detect"
	case "$(uname -m)" in arm64|aarch64) ;; *) die "the container build fetches arm64 Zig: run it on an arm64 host or pass an existing bench/detect-arm" ;; esac
	cd "$root/bench"
	if [ ! -d tf-frontend ]; then
		git clone -q --depth 1 --filter=blob:none --sparse https://github.com/tensorflow/tensorflow.git tf-frontend
		(cd tf-frontend && git sparse-checkout set tensorflow/lite/experimental/microfrontend/lib)
	fi
	if ! ls tflite-micro/gen/*/lib/libtensorflow-microlite.a > /dev/null 2>&1; then
		docker run --rm -v "$PWD":/work ubuntu:24.04 bash /work/build-lib.sh
	fi
	docker run --rm -v "$PWD":/work ubuntu:24.04 bash /work/compile-bench.sh
	[ -x detect-arm ] || die "bench/detect-arm was not built: see the compiler output above"
	cd "$root"
}

fetch_models() {
	mkdir -p "$root/bench/models"
	for m in $MODELS; do
		for ext in json tflite; do
			f="$root/bench/models/$m.$ext"
			[ -s "$f" ] && continue
			echo "== fetching $m.$ext"
			curl -sfL -o "$f" "https://raw.githubusercontent.com/$MODELS_REPO/$MODELS_COMMIT/models/v2/$m.$ext" \
				|| { rm -f "$f"; die "could not fetch $m.$ext from $MODELS_REPO: check the network"; }
		done
	done
}

if [ $skip_build -eq 0 ]; then
	build_echosat
	build_detector
	fetch_models
fi
[ -x "$build/echosat" ] || die "$build/echosat is missing: run without --skip-build"
[ -x "$root/bench/detect-arm" ] || die "bench/detect-arm is missing: run without --skip-build"
for m in $MODELS; do
	[ -s "$root/bench/models/$m.tflite" ] && [ -s "$root/bench/models/$m.json" ] || die "model $m is missing in bench/models: run without --skip-build"
done

# One SSH connection for everything, so that a password is asked only once
sshdir=$(mktemp -d)
trap 'ssh -O exit -o ControlPath="$sshdir/c" "root@$host" > /dev/null 2>&1 || true; rm -rf "$sshdir"' EXIT
# extra ssh options, such as -i KEYFILE, come from ECHO_SSH_OPTIONS
read -r -a extra_opts <<< "${ECHO_SSH_OPTIONS:-}"
ssh_opts=("${extra_opts[@]}" -o ControlMaster=auto -o ControlPath="$sshdir/c" -o ControlPersist=120 -o StrictHostKeyChecking=accept-new)
remote() { ssh "${ssh_opts[@]}" "root@$host" "$@"; }

# put LOCAL REMOTE MODE: copies a file through the SSH connection (the Echo has no scp)
put() {
	remote "cat > '$2' && chmod $3 '$2'" < "$1" || die "could not copy $1 to $2 on $host"
}

echo "== connecting to root@$host"
mac=$(remote "cat /sys/class/net/wlan0/address") || die "cannot log in to root@$host: check the address and that SSH is up"
case "$mac" in [0-9a-f][0-9a-f]:*) ;; *) die "unexpected MAC address from the Echo: $mac" ;; esac
mac_plain=$(echo "$mac" | tr -d ':' | tr 'A-F' 'a-f')

stage=/tmp/echosat-install
remote "rm -rf $stage && mkdir -p $stage/mww" || die "cannot create $stage on the Echo"
echo "== uploading"
put "$build/echosat" $stage/echosat 755
put "$root/bench/detect-arm" $stage/mww-detect 755
put "$root/deploy/echosat-supervise" $stage/echosat-supervise 755
put "$root/deploy/S96echosat" $stage/S96echosat 755
put "$root/deploy/avahi/sendspin.service" $stage/sendspin.service 644
sed "s/@MAC@/$mac_plain/" "$root/deploy/avahi/esphome.service.in" | remote "cat > $stage/esphome.service && chmod 644 $stage/esphome.service" \
	|| die "could not copy the Avahi service file"
for m in $MODELS; do
	put "$root/bench/models/$m.tflite" "$stage/mww/$m.tflite" 644
	put "$root/bench/models/$m.json" "$stage/mww/$m.json" 644
done

echo "== installing"
remote 'sh -s' <<REMOTE || die "installation on the Echo failed: the service is stopped, run the script again"
set -e
[ -x /etc/init.d/S96echosat ] && /etc/init.d/S96echosat stop || true
# the satellite replaces the music player of the image
if [ -e /etc/init.d/S95mpd ]; then
	/etc/init.d/S95mpd stop || true
	mkdir -p /home/root/disabled-services
	mv /etc/init.d/S95mpd /home/root/disabled-services/S95mpd
fi
mkdir -p /usr/local/share/mww /var/lib/echosat /etc/avahi/services
mv $stage/echosat /usr/local/bin/echosat
mv $stage/mww-detect /usr/local/bin/mww-detect
mv $stage/echosat-supervise /usr/local/bin/echosat-supervise
mv $stage/mww/* /usr/local/share/mww/
mv $stage/esphome.service $stage/sendspin.service /etc/avahi/services/
mv $stage/S96echosat /etc/init.d/S96echosat
rm -rf $stage
# avahi announces the new service files on its own; a reload makes sure
[ -x /etc/init.d/S50avahi-daemon ] && /etc/init.d/S50avahi-daemon restart > /dev/null 2>&1 || true
/etc/init.d/S96echosat start
REMOTE

cat <<DONE

Installed on $host ($mac). Home Assistant finds the device itself (ESPHome
integration, name echo-satellite). Log: /var/lib/echosat/echosat.log

Music Assistant (Sendspin) needs a pairing token the first time:
  ssh root@$host /usr/local/bin/echosat -sendspin-token
Enter it in Music Assistant when the player asks for it.
DONE
