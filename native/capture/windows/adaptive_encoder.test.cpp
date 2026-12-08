// Exercise the actual WebRTC adapter with a codec that delays one keyframe.
#define WEBRTC_WIN 1
#define RTC_ENABLE_H265 1
#define NOMINMAX 1
// Match the release WebRTC SDK's inline checks, then enable this fixture's asserts.
#define NDEBUG
#include "adaptive_encoder.cpp"
#undef NDEBUG

#include <cassert>

#include "rtc_base/experiments/encoder_speed_experiment.h"

using namespace piik::capture::windows;

class DelayedKeyframeEncoder final : public piik::capture::windows::VideoEncoder {
 public:
  DelayedKeyframeEncoder(std::vector<bool>& requests, std::vector<UINT32>& bitrates)
      : VideoEncoder(piik::capture::OutputKind::h264, "fixture", "fixture"),
        requests_(requests), bitrates_(bitrates) {}
  EncodedAccessUnit Encode(ID3D11Texture2D*, UINT64 timestamp, bool key,
      EncoderClock::time_point) override {
    requests_.push_back(key);
    return {timestamp, key && requests_.size() != 2, {1, 2, 3}};
  }
  UINT32 SetBitrate(UINT32 bitrate) override {
    bitrates_.push_back(bitrate);
    return bitrate;
  }

 private:
  std::vector<bool>& requests_;
  std::vector<UINT32>& bitrates_;
};

class Frames final : public webrtc::EncodedImageCallback {
 public:
  void OnFrameDropped(uint32_t, int, bool) override { assert(false); }
  Result OnEncodedImage(const webrtc::EncodedImage& image,
      const webrtc::CodecSpecificInfo*) override {
    keys.push_back(image.IsKey());
    return Result(Result::OK);
  }
  std::vector<bool> keys;
};

class AnnexBEncoder final : public piik::capture::windows::VideoEncoder {
 public:
  AnnexBEncoder() : VideoEncoder(piik::capture::OutputKind::h264, "fixture", "fixture") {}
  EncodedAccessUnit Encode(ID3D11Texture2D*, UINT64 timestamp, bool key,
      EncoderClock::time_point) override {
    return {timestamp, key, {0, 0, 0, 1, key ? UINT8{0x65} : UINT8{0x41}, 0x88}};
  }
  UINT32 SetBitrate(UINT32 bitrate) override { return bitrate; }
};

class Av1Encoder final : public piik::capture::windows::VideoEncoder {
 public:
  Av1Encoder() : VideoEncoder(piik::capture::OutputKind::av1, "fixture-av1", "fixture-av1") {}
  EncodedAccessUnit Encode(ID3D11Texture2D*, UINT64 timestamp, bool key,
      EncoderClock::time_point) override {
    // Temporal delimiter, then a sequence header and a key or inter frame OBU.
    if (key) return {timestamp, true, {0x12, 0, 0x0a, 1, 0, 0x32, 2, 0x10, 0x01}};
    return {timestamp, false, {0x12, 0, 0x32, 2, 0x30, 0x01}};
  }
  UINT32 SetBitrate(UINT32 bitrate) override { return bitrate; }
};

ComPtr<ID3D11Texture2D> Nv12(ID3D11Device* device, UINT32 width, UINT32 height) {
  D3D11_TEXTURE2D_DESC description{};
  description.Width = width;
  description.Height = height;
  description.MipLevels = 1;
  description.ArraySize = 1;
  description.Format = DXGI_FORMAT_NV12;
  description.SampleDesc.Count = 1;
  description.Usage = D3D11_USAGE_STAGING;
  description.CPUAccessFlags = D3D11_CPU_ACCESS_READ;
  ComPtr<ID3D11Texture2D> texture;
  Check(device->CreateTexture2D(&description, nullptr, &texture), "fixture-nv12");
  return texture;
}

void CheckAv1Hardware(ID3D11Device* device) {
  const VideoProfile ceiling{1280, 720, 30, 2'500'000};
  std::vector<std::pair<UINT32, UINT32>> factory_sizes;
  AdaptiveEncoder encoder(piik::capture::OutputKind::av1, ceiling, device,
      [&](const VideoProfile& profile) {
        factory_sizes.emplace_back(profile.width, profile.height);
        return std::make_unique<Av1Encoder>();
      });
  // AV1 hardware keeps the larger AV1 minimum surface.
  const auto output = encoder.Encode([&](UINT32 width, UINT32 height) {
    assert(width == 256 && height == 144);
    return Nv12(device, width, height);
  }, 160, 90, 1'000'000, true, ceiling.bit_rate);
  assert(output && output->access_unit.key_frame && output->width == 256);
  assert(factory_sizes == (std::vector<std::pair<UINT32, UINT32>>{{256, 144}}));

  const auto env = webrtc::CreateEnvironment();
  Failure failure;
  HardwareEncoder hardware(env, ceiling, [](const VideoProfile&) {
    return std::make_unique<Av1Encoder>();
  }, nullptr, failure, nullptr, piik::capture::OutputKind::av1);
  webrtc::VideoCodec config{};
  config.codecType = webrtc::kVideoCodecH264;
  config.width = 640;
  config.height = 360;
  config.maxFramerate = 30;
  config.startBitrate = 1000;
  const webrtc::VideoEncoder::Settings settings(webrtc::VideoEncoder::Capabilities(false), 1, 1200);
  assert(hardware.InitEncode(&config, settings) == WEBRTC_VIDEO_CODEC_ENCODER_FAILURE);
  try {
    failure.Rethrow();
    assert(false);
  } catch (const GateFailure& error) {
    assert(error.stage() == "adaptive-av1-config");
  }
  Failure fresh;
  HardwareEncoder av1(env, ceiling, [](const VideoProfile&) {
    return std::make_unique<Av1Encoder>();
  }, nullptr, fresh, nullptr, piik::capture::OutputKind::av1);
  config.codecType = webrtc::kVideoCodecAV1;
  config.SetScalabilityMode(webrtc::ScalabilityMode::kL1T3);
  assert(av1.InitEncode(&config, settings) == WEBRTC_VIDEO_CODEC_ENCODER_FAILURE);
  config.SetScalabilityMode(webrtc::ScalabilityMode::kL1T1);
  Failure accepted;
  HardwareEncoder single(env, ceiling, [](const VideoProfile&) {
    return std::make_unique<Av1Encoder>();
  }, nullptr, accepted, nullptr, piik::capture::OutputKind::av1);
  assert(single.InitEncode(&config, settings) == WEBRTC_VIDEO_CODEC_OK);
  const auto info = single.GetEncoderInfo();
  assert(info.implementation_name == "fixture-av1" && !info.is_qp_trusted.value_or(true));
  assert(!info.scaling_settings.thresholds);
}

void CheckAv1Software(ID3D11Device* device) {
  // The test backend runs WebRTC's libaom through the same adaptation pipeline.
  const VideoProfile ceiling{320, 180, 30, 600'000};
  AdaptiveEncoder encoder(piik::capture::OutputKind::av1, ceiling, device, nullptr);
  Av1Stream stream;
  bool key = false;
  for (UINT64 frame = 1; frame <= 3; ++frame) {
    const auto output = encoder.Encode([&](UINT32 width, UINT32 height) {
      return Nv12(device, width, height);
    }, 320, 180, frame * 333'333, frame == 1, ceiling.bit_rate);
    if (!output) continue;
    auto bytes = output->access_unit.bytes;
    const bool normalized_key = stream.Normalize(bytes);
    assert(normalized_key == output->access_unit.key_frame);
    // libaom already carries the sequence header on its key frame.
    assert(bytes == output->access_unit.bytes);
    key = key || normalized_key;
  }
  assert(key);
}

void CheckH264BitrateCompensation() {
  constexpr UINT32 ceiling = 20'000'000;
  const auto at_fps = [=](UINT32 bitrate, double fps) {
    return HardwareBitrateForCadence(bitrate, 60, fps, ceiling);
  };
  assert(at_fps(14'840'000, 1) == 18'550'000);
  assert(at_fps(6'960'000, 1) == 8'700'000);
  assert(at_fps(14'610'000, 3) == 18'262'500);
  assert(at_fps(14'610'000, 30) == 18'262'500);  // Lagging estimate on resume.
  assert(at_fps(14'610'000, 58) == 15'113'793);
  assert(at_fps(14'610'000, 60) == 14'610'000);
  assert(at_fps(16'000'000, 55) == 17'454'545);
  assert(at_fps(ceiling, 30) == ceiling);
  assert(at_fps(ceiling, 55) == ceiling);
  assert(at_fps(ceiling, 60) == ceiling);
  assert(HardwareBitrateForCadence(220'000'000, 60, 1, 300'000'000) == 240'000'000);
  assert(HardwareBitrateForCadence(300'000'000, 60, 60, 300'000'000) == 240'000'000);
}

void CheckH264EncodeSize(ID3D11Device* device) {
  const VideoProfile ceiling{1280, 720, 30, 2'500'000};
  std::vector<std::pair<UINT32, UINT32>> factory_sizes;
  AdaptiveEncoder encoder(piik::capture::OutputKind::h264, ceiling, device,
      [&](const VideoProfile& profile) {
        factory_sizes.emplace_back(profile.width, profile.height);
        return std::make_unique<AnnexBEncoder>();
      });
  const auto check_frame = [&](UINT32 source_width, UINT32 source_height,
                               UINT32 expected_width, UINT32 expected_height,
                               UINT64 timestamp) {
    const auto output = encoder.Encode([&](UINT32 width, UINT32 height) {
      assert(width == expected_width && height == expected_height);
      D3D11_TEXTURE2D_DESC description{};
      description.Width = width;
      description.Height = height;
      description.MipLevels = 1;
      description.ArraySize = 1;
      description.Format = DXGI_FORMAT_NV12;
      description.SampleDesc.Count = 1;
      description.Usage = D3D11_USAGE_STAGING;
      description.CPUAccessFlags = D3D11_CPU_ACCESS_READ;
      ComPtr<ID3D11Texture2D> texture;
      Check(device->CreateTexture2D(&description, nullptr, &texture), "fixture-nv12");
      return texture;
    }, source_width, source_height, timestamp, true, ceiling.bit_rate);
    assert(output && output->width == expected_width && output->height == expected_height);
  };
  check_frame(160, 28, 176, 144, 1'000'000);
  check_frame(640, 360, 640, 360, 2'000'000);
  const std::vector<std::pair<UINT32, UINT32>> expected{{176, 144}, {640, 360}};
  assert(factory_sizes == expected);
}

int main() {
  CheckH264BitrateCompensation();
  assert(kDefaultVideoProfile.gop_frames() == 1800);
  VideoProfile gop_profile = kDefaultVideoProfile;
  gop_profile.frame_rate = 60;
  assert(gop_profile.gop_frames() == 3600);
  gop_profile.frame_rate = 240;
  assert(gop_profile.gop_frames() == 14400);

  const CaptureFieldTrials realtime(false), quality(true);
  assert(webrtc::EncoderSpeedExperiment(realtime).GetComplexity(webrtc::kVideoCodecVP8, false) ==
         webrtc::VideoCodecComplexity::kComplexityNormal);
  assert(webrtc::EncoderSpeedExperiment(quality).GetComplexity(webrtc::kVideoCodecVP8, false) ==
         webrtc::VideoCodecComplexity::kComplexityHigh);

  const VideoProfile profile{64, 64, 30, 300'000};
  const auto env = webrtc::CreateEnvironment();
  Failure failure;
  std::vector<bool> requests;
  std::vector<UINT32> bitrates;
  HardwareBitrateStats bitrate_stats;
  HardwareEncoder encoder(env, profile, [&](const VideoProfile&) {
    return std::make_unique<DelayedKeyframeEncoder>(requests, bitrates);
  }, nullptr, failure, &bitrate_stats);
  webrtc::VideoCodec config{};
  config.codecType = webrtc::kVideoCodecH264;
  config.width = 64;
  config.height = 64;
  config.maxFramerate = 30;
  config.startBitrate = 300;
  assert(encoder.InitEncode(&config, webrtc::VideoEncoder::Settings(
      webrtc::VideoEncoder::Capabilities(false), 1, 1200)) == WEBRTC_VIDEO_CODEC_OK);
  assert(bitrate_stats.adjusted_bitrate_bps.load() == 300'000);
  assert(bitrate_stats.applied_bitrate_bps.load() == 300'000);
  Frames frames;
  encoder.RegisterEncodeCompleteCallback(&frames);
  ComPtr<ID3D11Device> device;
  Check(D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_WARP, nullptr, 0, nullptr, 0,
      D3D11_SDK_VERSION, &device, nullptr, nullptr), "fixture-warp");
  Readback readback(device.Get(), failure);
  for (int i = 0; i < 4; ++i) {
    auto buffer = webrtc::make_ref_counted<NativeVideoFrameBuffer>(
        nullptr, 64, 64, (i + 1) * 333'333, readback, EncoderClock::time_point::max());
    const auto frame = webrtc::VideoFrame::Builder().set_video_frame_buffer(buffer)
        .set_timestamp_us((i + 1) * 33'333).build();
    const std::vector<webrtc::VideoFrameType> requested{
        i == 1 ? webrtc::VideoFrameType::kVideoFrameKey : webrtc::VideoFrameType::kVideoFrameDelta};
    assert(encoder.Encode(frame, &requested) == WEBRTC_VIDEO_CODEC_OK);
    failure.Rethrow();
  }
  // Delta output remains usable; only an actual recovery frame clears the request.
  if (requests != std::vector<bool>{true, true, true, false} ||
      frames.keys != std::vector<bool>{true, false, true, false}) {
    std::cerr << "A delayed keyframe lost its pending recovery request\n";
    return 1;
  }
  webrtc::VideoBitrateAllocation bitrate;
  assert(bitrate.SetBitrate(0, 0, 200'000));
  encoder.SetRates(webrtc::VideoEncoder::RateControlParameters(bitrate, 15.0));
  failure.Rethrow();
  assert(bitrate_stats.adjusted_bitrate_bps.load() == 200'000);
  assert(bitrate_stats.applied_bitrate_bps.load() == 250'000);
  assert(bitrates == std::vector<UINT32>{250'000});
  encoder.SetRates(webrtc::VideoEncoder::RateControlParameters({}, 15.0));
  assert(bitrate_stats.adjusted_bitrate_bps.load() == 0);
  assert(bitrate_stats.applied_bitrate_bps.load() == 250'000);
  assert(bitrates == std::vector<UINT32>{250'000});
  assert(encoder.Release() == WEBRTC_VIDEO_CODEC_OK);
  assert(bitrate_stats.adjusted_bitrate_bps.load() == 0);
  assert(bitrate_stats.applied_bitrate_bps.load() == 0);
  try {
    CheckH264EncodeSize(device.Get());
    CheckAv1Hardware(device.Get());
    CheckAv1Software(device.Get());
  } catch (const GateFailure& error) {
    std::cerr << "Adaptive encoder check failed: stage=" << error.stage()
              << " hr=0x" << std::hex << static_cast<UINT32>(error.result())
              << std::dec << " detail=" << error.what() << '\n';
    return 1;
  } catch (const std::exception& error) {
    std::cerr << "Adaptive encoder check failed: " << error.what() << '\n';
    return 1;
  }
}
