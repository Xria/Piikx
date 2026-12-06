#include "nvenc_h264_encoder.h"

#include <cassert>
#include <initializer_list>

using namespace piik::capture::windows;

namespace {

constexpr wchar_t kBackendVariable[] = L"PIIK_WINDOWS_H264_BACKEND";

void CheckBackend(const wchar_t* value, H264Backend expected) {
  assert(SetEnvironmentVariableW(kBackendVariable, value));
  assert(ReadH264Backend() == expected);
}

void CheckInvalidBackend(const wchar_t* value) {
  assert(SetEnvironmentVariableW(kBackendVariable, value));
  try {
    ReadH264Backend();
    assert(false);
  } catch (const GateFailure& error) {
    assert(error.stage() == "h264-backend-config");
  }
}

void CheckFiller(std::vector<UINT8> bytes, std::initializer_list<UINT8> expected) {
  StripH264Filler(bytes);
  assert(bytes == std::vector<UINT8>(expected));
}

}  // namespace

int main() {
  CheckBackend(L"AuTo", H264Backend::automatic);
  CheckBackend(nullptr, H264Backend::automatic);
  CheckBackend(L"", H264Backend::automatic);
  CheckBackend(L"MfT", H264Backend::mft);
  CheckBackend(L"NVENC", H264Backend::nvenc);
  CheckInvalidBackend(L"bad");
  CheckInvalidBackend(L"nvenc-disabled");

  static_assert(NvEncVbvBufferBits(20'000'000, 60) == 1'000'000);
  static_assert(NvEncVbvBufferBits(100'000, 60) == 5'000);
  static_assert(NvEncVbvBufferBits(400'000, 30) == 26'667);
  static_assert(NvEncVbvBufferBits(84'000, 40) == 4'200);
  static_assert(NvEncVbvBufferBits(84'000, 41) == 6'147);

  CheckFiller({0, 0, 1, 12, 255, 128, 0, 0, 0, 1, 0x67, 0x64},
        {0, 0, 0, 1, 0x67, 0x64});
  CheckFiller({0, 0, 1, 0x67, 0x64, 0, 0, 0, 1, 12, 128, 0, 0, 1, 0x65, 1},
        {0, 0, 1, 0x67, 0x64, 0, 0, 1, 0x65, 1});
  CheckFiller({0, 0, 0, 1, 0x61, 0, 0, 3, 1, 0, 0, 1, 12, 128},
        {0, 0, 0, 1, 0x61, 0, 0, 3, 1});
  CheckFiller({0, 0, 0, 1, 12, 0, 0, 1, 0x6c, 0xff, 0x80}, {});
  CheckFiller({0, 0, 1, 12, 0, 0, 1, 0x61, 4, 0, 0, 1, 12, 0, 0, 0, 1, 0x61, 5},
        {0, 0, 1, 0x61, 4, 0, 0, 0, 1, 0x61, 5});
  CheckFiller({0, 0, 1, 0, 0, 0, 1, 12, 0, 0, 1},
        {0, 0, 1, 0, 0, 1});
  CheckFiller({1, 12}, {1, 12});
  CheckFiller({}, {});

  std::vector<UINT8> bytes{0, 0, 1, 0x65, 0, 0, 3, 1, 12};
  const auto original = bytes;
  const auto* storage = bytes.data();
  StripH264Filler(bytes);
  assert(bytes == original && bytes.data() == storage);
}
