#pragma once

#include "h264_encoder.h"

#include <functional>
#include <memory>

namespace piik::capture::windows {

// Direct NVENC session for H.264 or AV1, using the codec-specific bitstream
// checks shared with the Media Foundation path.
class NvEncEncoder final : public VideoEncoder {
 public:
  // The caller supplies a multithread-protected D3D11 device and serializes
  // each session, as with LiveEncoder.
  NvEncEncoder(ID3D11Device* device, const VideoProfile& profile,
               OutputKind codec = OutputKind::h264);
  ~NvEncEncoder() override;

  EncodedAccessUnit Encode(ID3D11Texture2D* texture, UINT64 timestamp100ns,
      bool force_key_frame,
      EncoderClock::time_point deadline = EncoderClock::time_point::max()) override;
  UINT32 SetBitrate(UINT32 bitrate) override;

 private:
  class Session;
  std::unique_ptr<Session> session_;
};

void StripH264Filler(std::vector<UINT8>& bytes);

constexpr UINT32 NvEncVbvBufferBits(UINT32 bitrate, UINT32 fps) {
  // Round a 50 ms budget up to whole frames, within two to three frames.
  const UINT64 frames = fps <= 40 ? 2 : 3;
  return static_cast<UINT32>((UINT64{bitrate} * frames + fps - 1) / fps);
}

// PIIK_WINDOWS_H264_BACKEND and PIIK_WINDOWS_AV1_BACKEND select auto, mft or
// nvenc. AV1 also accepts software: WebRTC's libaom, for tests on machines
// without an AV1 hardware encoder; it is never chosen otherwise.
enum class EncoderBackend { automatic, mft, nvenc, software };

EncoderBackend ReadEncoderBackend(OutputKind codec);
bool IsNvidiaAdapter(const Adapter& adapter);

using EncoderProbe = std::function<void(VideoEncoder&)>;
std::unique_ptr<VideoEncoder> CreateHardwareEncoder(const Adapter& adapter,
    const DeviceContext& device, UINT mft_index, VideoProfile profile,
    EncoderBackend backend, OutputKind codec, const EncoderProbe& probe = {});

}  // namespace piik::capture::windows
