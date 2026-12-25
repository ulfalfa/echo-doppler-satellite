// Benchmark for microWakeWord models: runs the detector core over a recorded
// file (16 kHz mono s16) as fast as possible and reports the CPU load it
// would cause in real time.
#include <time.h>

#include <cstdlib>
#include <vector>

#include "mww_core.h"

namespace {

double Now(clockid_t id) {
  timespec ts;
  clock_gettime(id, &ts);
  return ts.tv_sec + ts.tv_nsec * 1e-9;
}

std::vector<uint8_t> ReadFile(const char* path) {
  std::vector<uint8_t> data;
  FILE* f = fopen(path, "rb");
  if (!f) {
    fprintf(stderr, "cannot open %s\n", path);
    exit(1);
  }
  uint8_t buf[65536];
  size_t n;
  while ((n = fread(buf, 1, sizeof buf, f)) > 0) data.insert(data.end(), buf, buf + n);
  fclose(f);
  return data;
}

}  // namespace

int main(int argc, char** argv) {
  if (argc < 4) {
    fprintf(stderr, "usage: %s model.tflite audio.s16 cutoff [repeat]\n", argv[0]);
    return 2;
  }
  const int repeat = argc > 4 ? atoi(argv[4]) : 1;
  std::vector<uint8_t> model = ReadFile(argv[1]);
  std::vector<uint8_t> audioBytes = ReadFile(argv[2]);
  const int16_t* audio = reinterpret_cast<const int16_t*>(audioBytes.data());
  const size_t numSamples = audioBytes.size() / 2;

  static mww::WakeWord ww;
  if (!ww.Init(model.data(), static_cast<float>(atof(argv[3])))) return 1;
  printf("arena used %zu bytes, model input stride %d\n", ww.arena_used(), ww.input_stride());

  long steps = 0, events = 0;
  bool wasDetected = false;
  const double cpu0 = Now(CLOCK_PROCESS_CPUTIME_ID);
  for (int r = 0; r < repeat; r++) {
    const int16_t* p = audio;
    size_t left = numSamples;
    while (left > 0) {
      bool detected = false, failed = false;
      size_t used = ww.Consume(p, left, &detected, &failed);
      if (failed) return 1;
      p += used;
      left -= used;
      steps++;
      if (detected && !wasDetected && r == 0) {
        events++;
        printf("DETECTED at %.2f s\n", steps * 0.010);
      }
      wasDetected = detected;
    }
  }
  const double cpu = Now(CLOCK_PROCESS_CPUTIME_ID) - cpu0;
  const double audioSec = static_cast<double>(numSamples) * repeat / mww::kSampleRate;
  printf("detection events: %ld, max probability %.3f\n", events, ww.max_mean());
  printf("audio %.1f s, cpu %.2f s, CPU LOAD (one core): %.1f %%\n", audioSec, cpu,
         cpu / audioSec * 100.0);
  return 0;
}
