// Streaming microWakeWord inference as in ESPHome's micro_wake_word:
// micro frontend (40 mel channels) -> int8 streaming TFLite model -> mean of
// the last few probabilities compared with a cutoff.
#pragma once

#include <algorithm>
#include <cstdint>
#include <cstdio>

#include "tensorflow/lite/experimental/microfrontend/lib/frontend.h"
#include "tensorflow/lite/experimental/microfrontend/lib/frontend_util.h"
#include "tensorflow/lite/micro/micro_allocator.h"
#include "tensorflow/lite/micro/micro_interpreter.h"
#include "tensorflow/lite/micro/micro_mutable_op_resolver.h"
#include "tensorflow/lite/micro/micro_resource_variable.h"
#include "tensorflow/lite/micro/schema/schema_generated.h"

namespace mww {

constexpr int kSampleRate = 16000;
constexpr int kArenaSize = 64 * 1024;
constexpr int kSlidingWindow = 5;
constexpr int kStepMs = 10;

class WakeWord {
 public:
  // model must stay valid for the lifetime of the object.
  bool Init(const uint8_t* model, float cutoff) {
    cutoff_ = cutoff;
    resolver_.AddCallOnce();
    resolver_.AddVarHandle();
    resolver_.AddReadVariable();
    resolver_.AddAssignVariable();
    resolver_.AddReshape();
    resolver_.AddStridedSlice();
    resolver_.AddConcatenation();
    resolver_.AddConv2D();
    resolver_.AddDepthwiseConv2D();
    resolver_.AddFullyConnected();
    resolver_.AddLogistic();
    resolver_.AddQuantize();
    resolver_.AddSplitV();
    allocator_ = tflite::MicroAllocator::Create(arena_, kArenaSize);
    vars_ = tflite::MicroResourceVariables::Create(allocator_, 20);
    interp_ = new (interp_buf_)
        tflite::MicroInterpreter(tflite::GetModel(model), resolver_, allocator_, vars_);
    if (interp_->AllocateTensors() != kTfLiteOk) {
      fprintf(stderr, "AllocateTensors failed (arena %d bytes)\n", kArenaSize);
      return false;
    }
    in_ = interp_->input(0);
    out_ = interp_->output(0);
    stride_ = in_->dims->size >= 3 ? in_->dims->data[1] : 1;
    FrontendConfig config;
    Configure(&config);
    if (!FrontendPopulateState(&config, &frontend_, kSampleRate)) {
      fprintf(stderr, "frontend init failed\n");
      return false;
    }
    return true;
  }

  // Clears the probability window, e.g. after a detection.
  void Reset() {
    filled_ = 0;
    wpos_ = 0;
  }

  // Consumes samples until one 10 ms feature step was computed or the input
  // is used up, and returns how many samples were consumed. *detected is set
  // when the sliding-window mean exceeded the cutoff after this call.
  size_t Consume(const int16_t* samples, size_t n, bool* detected, bool* failed) {
    *detected = false;
    size_t read = 0;
    FrontendOutput fo = FrontendProcessSamples(&frontend_, samples, n, &read);
    if (fo.size == 0) return read;
    int8_t* dst = in_->data.int8 + pending_ * fo.size;
    for (size_t i = 0; i < fo.size; i++) dst[i] = Quantize(fo.values[i]);
    if (++pending_ < stride_) return read;
    pending_ = 0;
    if (interp_->Invoke() != kTfLiteOk) {
      *failed = true;
      return read;
    }
    window_[wpos_] = out_->type == kTfLiteInt8 ? (out_->data.int8[0] + 128) / 256.0f
                                               : out_->data.uint8[0] / 255.0f;
    wpos_ = (wpos_ + 1) % kSlidingWindow;
    if (filled_ < kSlidingWindow) filled_++;
    if (filled_ == kSlidingWindow) {
      float mean = 0;
      for (float w : window_) mean += w;
      mean /= kSlidingWindow;
      max_mean_ = std::max(max_mean_, mean);
      *detected = mean > cutoff_;
    }
    return read;
  }

  float max_mean() const { return max_mean_; }
  size_t arena_used() const { return interp_->arena_used_bytes(); }
  int input_stride() const { return stride_; }

 private:
  // Same settings as ESPHome's micro_wake_word preprocessor.
  static void Configure(FrontendConfig* c) {
    c->window.size_ms = 30;
    c->window.step_size_ms = kStepMs;
    c->filterbank.num_channels = 40;
    c->filterbank.lower_band_limit = 125.0;
    c->filterbank.upper_band_limit = 7500.0;
    c->noise_reduction.smoothing_bits = 10;
    c->noise_reduction.even_smoothing = 0.025;
    c->noise_reduction.odd_smoothing = 0.06;
    c->noise_reduction.min_signal_remaining = 0.05;
    c->pcan_gain_control.enable_pcan = 1;
    c->pcan_gain_control.strength = 0.95;
    c->pcan_gain_control.offset = 80.0;
    c->pcan_gain_control.gain_bits = 21;
    c->log_scale.enable_log = 1;
    c->log_scale.scale_shift = 6;
  }

  static int8_t Quantize(uint16_t v) {
    int32_t q = (static_cast<int32_t>(v) * 256 + 333) / 666 - 128;
    return static_cast<int8_t>(std::max(-128, std::min(127, q)));
  }

  alignas(16) uint8_t arena_[kArenaSize];
  alignas(16) uint8_t interp_buf_[sizeof(tflite::MicroInterpreter)];
  tflite::MicroMutableOpResolver<16> resolver_;
  tflite::MicroAllocator* allocator_ = nullptr;
  tflite::MicroResourceVariables* vars_ = nullptr;
  tflite::MicroInterpreter* interp_ = nullptr;
  TfLiteTensor* in_ = nullptr;
  TfLiteTensor* out_ = nullptr;
  FrontendState frontend_;
  float cutoff_ = 0;
  int stride_ = 1;
  int pending_ = 0;
  float window_[kSlidingWindow] = {0};
  int wpos_ = 0;
  int filled_ = 0;
  float max_mean_ = 0;
};

}  // namespace mww
