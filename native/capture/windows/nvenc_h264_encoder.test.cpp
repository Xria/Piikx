#include "nvenc_h264_encoder.h"

#include <cassert>
#include <initializer_list>

using namespace piik::capture::windows;

namespace {

constexpr wchar_t kBackendVariable[] = L"PIIK_WINDOWS_H264_BACKEND";
constexpr wchar_t kAv1BackendVariable[] = L"PIIK_WINDOWS_AV1_BACKEND";

void CheckBackend(const wchar_t* value, EncoderBackend expected,
                  piik::capture::OutputKind codec = piik::capture::OutputKind::h264) {
  assert(SetEnvironmentVariableW(
      codec == piik::capture::OutputKind::av1 ? kAv1BackendVariable : kBackendVariable, value));
  assert(ReadEncoderBackend(codec) == expected);
}

void CheckInvalidBackend(const wchar_t* value,
                         piik::capture::OutputKind codec = piik::capture::OutputKind::h264) {
  const bool av1 = codec == piik::capture::OutputKind::av1;
  assert(SetEnvironmentVariableW(av1 ? kAv1BackendVariable : kBackendVariable, value));
  try {
    ReadEncoderBackend(codec);
    assert(false);
  } catch (const GateFailure& error) {
    assert(error.stage() == (av1 ? "av1-backend-config" : "h264-backend-config"));
  }
}

void CheckFiller(std::vector<UINT8> bytes, std::initializer_list<UINT8> expected) {
  StripH264Filler(bytes);
  assert(bytes == std::vector<UINT8>(expected));
}

}  // namespace

int main() {
  CheckBackend(L"AuTo", EncoderBackend::automatic);
  CheckBackend(nullptr, EncoderBackend::automatic);
  CheckBackend(L"", EncoderBackend::automatic);
  CheckBackend(L"MfT", EncoderBackend::mft);
  CheckBackend(L"NVENC", EncoderBackend::nvenc);
  CheckInvalidBackend(L"bad");
  CheckInvalidBackend(L"nvenc-disabled");
  // The software test encoder exists only for AV1, under its own variable.
  CheckInvalidBackend(L"software");
  assert(SetEnvironmentVariableW(kBackendVariable, nullptr));
  const auto av1 = piik::capture::OutputKind::av1;
  CheckBackend(nullptr, EncoderBackend::automatic, av1);
  CheckBackend(L"SOFTWARE", EncoderBackend::software, av1);
  CheckBackend(L"nvenc", EncoderBackend::nvenc, av1);
  CheckBackend(L"mft", EncoderBackend::mft, av1);
  CheckInvalidBackend(L"libaom", av1);
  CheckInvalidBackend(L"software-1", av1);
  assert(SetEnvironmentVariableW(kAv1BackendVariable, nullptr));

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
