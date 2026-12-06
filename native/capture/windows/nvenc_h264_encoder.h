#pragma once

#include "h264_encoder.h"

#include <functional>
#include <memory>

namespace piik::capture::windows {

class NvEncH264Encoder final : public VideoEncoder {
 public:
  // The caller supplies a multithread-protected D3D11 device and serializes
  // each session, as with LiveEncoder.
  NvEncH264Encoder(ID3D11Device* device, const VideoProfile& profile);
  ~NvEncH264Encoder() override;

  EncodedAccessUnit Encode(ID3D11Texture2D* texture, UINT64 timestamp100ns,
      bool force_key_frame,
      EncoderClock::time_point deadline = EncoderClock::time_point::max()) override;
  void SetBitrate(UINT32 bitrate) override;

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

enum class H264Backend { automatic, mft, nvenc };

H264Backend ReadH264Backend();
bool IsNvidiaAdapter(const Adapter& adapter);

using H264Probe = std::function<void(VideoEncoder&)>;
std::unique_ptr<VideoEncoder> CreateH264Encoder(const Adapter& adapter,
    const DeviceContext& device, UINT mft_index, const VideoProfile& profile,
    H264Backend backend, const H264Probe& probe = {});

}  // namespace piik::capture::windows
