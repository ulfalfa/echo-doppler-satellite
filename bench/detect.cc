// Wake word detector for the echosat satellite: reads 16 kHz mono s16 audio
// from stdin and opens (and immediately closes) a TCP connection to
// host:port whenever the wake word is heard.
#include <arpa/inet.h>
#include <sys/socket.h>
#include <unistd.h>

#include <cstdlib>
#include <cstring>
#include <vector>

#include "mww_core.h"

namespace {

constexpr int kRefractorySteps = 150;  // 1.5 s without new detections

std::vector<uint8_t> ReadFile(const char* path) {
  std::vector<uint8_t> data;
  FILE* f = fopen(path, "rb");
  if (!f) {
    fprintf(stderr, "mww-detect: cannot open %s\n", path);
    exit(1);
  }
  uint8_t buf[4096];
  size_t n;
  while ((n = fread(buf, 1, sizeof buf, f)) > 0) data.insert(data.end(), buf, buf + n);
  fclose(f);
  return data;
}

void NotifyWake(const sockaddr_in& addr) {
  int fd = socket(AF_INET, SOCK_STREAM, 0);
  if (fd < 0 || connect(fd, reinterpret_cast<const sockaddr*>(&addr), sizeof addr) < 0)
    perror("mww-detect: notify satellite");
  if (fd >= 0) close(fd);
}

}  // namespace

int main(int argc, char** argv) {
  if (argc != 5) {
    fprintf(stderr, "usage: %s model.tflite cutoff host port < audio.s16\n", argv[0]);
    return 2;
  }
  std::vector<uint8_t> model = ReadFile(argv[1]);
  sockaddr_in addr;
  memset(&addr, 0, sizeof addr);
  addr.sin_family = AF_INET;
  addr.sin_port = htons(static_cast<uint16_t>(atoi(argv[4])));
  if (inet_pton(AF_INET, argv[3], &addr.sin_addr) != 1) {
    fprintf(stderr, "mww-detect: %s is not an IPv4 address\n", argv[3]);
    return 2;
  }
  static mww::WakeWord ww;
  if (!ww.Init(model.data(), static_cast<float>(atof(argv[2])))) return 1;
  fprintf(stderr, "mww-detect: ready (arena %zu bytes, stride %d)\n", ww.arena_used(),
          ww.input_stride());

  int16_t buf[512];
  int quiet_steps = 0;
  size_t have;
  while ((have = fread(buf, sizeof(int16_t), 512, stdin)) > 0) {
    const int16_t* p = buf;
    size_t left = have;
    while (left > 0) {
      bool detected = false, failed = false;
      size_t used = ww.Consume(p, left, &detected, &failed);
      if (failed) {
        fprintf(stderr, "mww-detect: model invoke failed\n");
        return 1;
      }
      p += used;
      left -= used;
      if (quiet_steps > 0) {
        quiet_steps--;
      } else if (detected) {
        fprintf(stderr, "mww-detect: wake word detected\n");
        NotifyWake(addr);
        ww.Reset();
        quiet_steps = kRefractorySteps;
      }
    }
  }
  fprintf(stderr, "mww-detect: audio input closed\n");
  return 1;
}
