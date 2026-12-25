#!/bin/bash
# Runs inside an ubuntu container: cross-compiles bench.cc against the ARMv7 tflite-micro library.
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
if [ ! -x /work/.zig/zig ]; then
  apt-get update -qq && apt-get install -y -qq curl xz-utils ca-certificates >/dev/null
  mkdir -p /work/.zig && curl -sfL https://ziglang.org/download/0.13.0/zig-linux-aarch64-0.13.0.tar.xz | tar xJ -C /work/.zig --strip-components=1
fi
TFLM=/work/tflite-micro
DL=$TFLM/tensorflow/lite/micro/tools/make/downloads
LIB=$(ls $TFLM/gen/*/lib/libtensorflow-microlite.a)
ZIG="/work/.zig/zig"
FE=/work/tf-frontend/tensorflow/lite/experimental/microfrontend/lib
KISS=$DL/kissfft
FLAGS="-target arm-linux-musleabihf -mcpu=cortex_a8 -mfpu=neon -O3 -DFIXED_POINT=16"
OBJ=/work/obj; rm -rf $OBJ; mkdir -p $OBJ
for f in window window_util filterbank filterbank_util frontend frontend_util log_lut log_scale log_scale_util noise_reduction noise_reduction_util pcan_gain_control pcan_gain_control_util; do
  $ZIG cc $FLAGS -I/work/tf-frontend -I$KISS -c $FE/$f.c -o $OBJ/$f.o
done
for f in fft fft_util; do
  $ZIG c++ $FLAGS -std=c++17 -I/work/tf-frontend -I$KISS -c $FE/$f.cc -o $OBJ/$f.o
done
$ZIG cc $FLAGS -I$KISS -c $KISS/kiss_fft.c -o $OBJ/kiss_fft.o
$ZIG cc $FLAGS -I$KISS -c $KISS/kiss_fftr.c -o $OBJ/kiss_fftr.o
for prog in bench detect; do
  $ZIG c++ $FLAGS -std=c++17 -static -DTF_LITE_STATIC_MEMORY -DTF_LITE_STRIP_ERROR_STRINGS \
    -I/work -I$TFLM -I/work/tf-frontend -I$DL/flatbuffers/include -I$DL/kissfft -I$DL/gemmlowp -I$DL/ruy \
    /work/$prog.cc $OBJ/*.o "$LIB" -o /work/$prog-arm 2>&1 | grep -v "warning\|note:\|\^\|^ *[0-9]* |\|^In file" | head -40 || true
done
ls -la /work/bench-arm /work/detect-arm
