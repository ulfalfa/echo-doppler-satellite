#!/bin/bash
# Runs inside an ubuntu container: builds tflite-micro as a static ARMv7 (Cortex-A8, musl) library.
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq curl xz-utils git make python3 python3-pip unzip ca-certificates g++ >/dev/null
cd /opt
curl -sfL -o zig.tar.xz https://ziglang.org/download/0.13.0/zig-linux-aarch64-0.13.0.tar.xz
tar xf zig.tar.xz && ln -sf /opt/zig-linux-aarch64-0.13.0/zig /usr/local/bin/zig
for t in cc c++ ar ranlib; do
  case $t in
    ar|ranlib) printf '#!/bin/sh\nexec zig %s "$@"\n' $t > /usr/local/bin/arm-$t ;;
    *) printf '#!/bin/sh\nexec zig %s -target arm-linux-musleabihf -mcpu=cortex_a8 -mfpu=neon "$@"\n' $t > /usr/local/bin/arm-$t ;;
  esac
  chmod +x /usr/local/bin/arm-$t
done
git clone --depth 1 -q https://github.com/tensorflow/tflite-micro.git /work/tflite-micro || true
cd /work/tflite-micro
make -f tensorflow/lite/micro/tools/make/Makefile -j"$(nproc)" \
  TARGET=linux TARGET_ARCH=armv7 BUILD_TYPE=release \
  CC=arm-cc CXX=arm-c++ AR="arm-ar" \
  microlite 2>&1 | tail -40
find gen -name "libtensorflow-microlite.a"
