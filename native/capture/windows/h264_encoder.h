#pragma once

#ifndef NOMINMAX
#define NOMINMAX
#endif
#include <windows.h>

#include <codecapi.h>
#include <d3d11.h>
#include <dxgi1_2.h>
#include <strmif.h>
#include <mfapi.h>
#include <mfidl.h>
#include <mftransform.h>
#include <wrl/client.h>

#include "av1_bitstream.h"
#include "capture_error.h"
#include "capture_output.h"
#include "mft_event_reader.h"

#include <chrono>
#include <iomanip>
#include <optional>
#include <sstream>
#include <stdexcept>
#include <string>
#include <utility>
#include <vector>

// Media Foundation hardware encoders for H.264 and AV1 share this activation,
// configuration and live-encode path; codec-specific checks follow OutputKind.
namespace piik::capture::windows {

using Microsoft::WRL::ComPtr;

inline constexpr UINT32 kVideoGopSeconds = 60;

enum class DegradationPreference {
  resolution,
  balanced,
  framerate,
};

struct VideoProfile final {
  UINT32 width = 1280;
  UINT32 height = 720;
  UINT32 frame_rate = 30;
  UINT32 bit_rate = 3'000'000;
  DegradationPreference preference = DegradationPreference::balanced;
  bool prefer_encoding_quality = false;

  UINT32 gop_frames() const { return frame_rate * kVideoGopSeconds; }
  LONGLONG frame_duration_100ns() const {
    return 10'000'000 / static_cast<LONGLONG>(frame_rate);
  }
  UINT32 quality_vs_speed() const { return prefer_encoding_quality ? 100 : 50; }
};

constexpr VideoProfile kDefaultVideoProfile{};
// Constrained High (no B pictures); a Constrained Baseline fallback is its subset.
inline constexpr char kH264ProfileLevelId[] = "640c34";
bool SupportsH264ProfileLevelId(const std::string& value);

struct Runtime final {
  Runtime() {
    Check(CoInitializeEx(nullptr, COINIT_MULTITHREADED), "com-initialize");
    com_started = true;
    Check(MFStartup(MF_VERSION, MFSTARTUP_FULL), "mf-startup");
    mf_started = true;
  }

  ~Runtime() {
    if (mf_started) {
      MFShutdown();
    }
    if (com_started) {
      CoUninitialize();
    }
  }

  bool com_started = false;
  bool mf_started = false;
};

struct Adapter final {
  UINT index = 0;
  DXGI_ADAPTER_DESC1 description = {};
  ComPtr<IDXGIAdapter1> value;
};

struct DeviceContext final {
  ComPtr<ID3D11Device> device;
  ComPtr<ID3D11DeviceContext> context;
  ComPtr<IMFDXGIDeviceManager> manager;
  D3D_FEATURE_LEVEL feature_level = D3D_FEATURE_LEVEL_9_1;
};

class ActivationList final {
 public:
  ActivationList() = default;
  ActivationList(const ActivationList&) = delete;
  ActivationList& operator=(const ActivationList&) = delete;
  ActivationList(ActivationList&& other) noexcept
      : values(std::exchange(other.values, nullptr)),
        count(std::exchange(other.count, 0)) {}

  ~ActivationList() {
    for (UINT32 index = 0; index < count; ++index) {
      values[index]->Release();
    }
    CoTaskMemFree(values);
  }

  IMFActivate** values = nullptr;
  UINT32 count = 0;
};

struct SelectedTransform final {
  SelectedTransform() = default;
  SelectedTransform(const SelectedTransform&) = delete;
  SelectedTransform& operator=(const SelectedTransform&) = delete;
  SelectedTransform(SelectedTransform&&) noexcept = default;
  SelectedTransform& operator=(SelectedTransform&&) = delete;
  ~SelectedTransform() { if (activation) activation->ShutdownObject(); }

  std::string name;
  std::string clsid;
  ComPtr<IMFActivate> activation;
  ComPtr<IMFTransform> transform;
  ComPtr<ICodecAPI> codec;
  ComPtr<IMFMediaEventGenerator> events;
};

struct NalSummary final {
  bool annex_b = false;
  bool sps = false;
  bool pps = false;
  bool idr = false;
  std::optional<std::string> profile_level_id;
};

std::vector<Adapter> EnumerateAdapters();
const Adapter& SelectAdapter(const std::vector<Adapter>& adapters, UINT index);
DeviceContext CreateDevice(const Adapter& adapter);
// Lists hardware NV12 encoders for H.264 or AV1. AV1 omits Intel's hybrid MFT.
ActivationList EnumerateHardwareEncoders(const Adapter& adapter,
                                         bool require_candidate = true,
                                         OutputKind kind = OutputKind::h264);
SelectedTransform ActivateTransform(const ActivationList& list, UINT index,
                                    IMFDXGIDeviceManager* manager);
std::wstring GetOptionalString(IMFAttributes* attributes, const GUID& key);
std::string NarrowAscii(const std::wstring& value);
std::string GuidString(const GUID& value);

// The hardware fixture uses the same configuration and output validation.
void SetU32(ICodecAPI* codec, const GUID& key, UINT32 expected,
            const std::string& name);
void ConfigureCodec(ICodecAPI* codec,
                    const VideoProfile& profile = kDefaultVideoProfile);
// A codec_profile of 0 leaves MF_MT_MPEG2_PROFILE to the encoder default.
ComPtr<IMFMediaType> CreateOutputType(
    const VideoProfile& profile = kDefaultVideoProfile,
    UINT32 codec_profile = eAVEncH264VProfile_High,
    OutputKind kind = OutputKind::h264);
// Returns the profile value the MFT accepted (0 for the AV1 default).
UINT32 SetOutputType(IMFTransform* transform,
                     const VideoProfile& profile = kDefaultVideoProfile,
                     OutputKind kind = OutputKind::h264);
ComPtr<IMFMediaType> CreateInputType(
    const VideoProfile& profile = kDefaultVideoProfile);
void ValidateMediaTypes(IMFTransform* transform,
                        const VideoProfile& profile,
                        UINT32 codec_profile,
                        OutputKind kind = OutputKind::h264);
void ValidateCodecReadback(ICodecAPI* codec,
                           const VideoProfile& profile = kDefaultVideoProfile);
void ForceKeyFrame(ICodecAPI* codec);
ComPtr<IMFSample> CreateCallerOutputSample(const MFT_OUTPUT_STREAM_INFO& info);
// codec_profile is the value SetOutputType accepted; output changes keep it.
ComPtr<IMFSample> PullOutput(const SelectedTransform& selected,
                             MFT_OUTPUT_STREAM_INFO& info,
                             const VideoProfile& profile,
                             UINT32 codec_profile,
                             OutputKind kind = OutputKind::h264);
ComPtr<IMFSample> CreateSurfaceSample(ID3D11Texture2D* texture,
                                      LONGLONG timestamp100ns,
                                      LONGLONG duration100ns);
std::optional<std::pair<size_t, size_t>> FindStartCode(
    const std::vector<UINT8>& bytes, size_t from);
NalSummary InspectAnnexB(const std::vector<UINT8>& bytes);
// ReadSample also normalizes the H.264 Level 1b spelling; AV1 reads raw bytes.
std::vector<UINT8> ReadSampleBytes(IMFSample* sample);
std::vector<UINT8> ReadSample(IMFSample* sample);

struct EncodedAccessUnit final {
  UINT64 timestamp100ns = 0;
  bool key_frame = false;
  std::vector<UINT8> bytes;
};

using EncoderClock = std::chrono::steady_clock;

void RequireEncoderTime(EncoderClock::time_point deadline);

class VideoEncoder {
 public:
  VideoEncoder(OutputKind kind, std::string name, std::string identity)
      : kind(kind), name(std::move(name)), identity(std::move(identity)) {}
  virtual ~VideoEncoder() = default;
  virtual EncodedAccessUnit Encode(ID3D11Texture2D* texture,
                                    UINT64 timestamp100ns,
                                    bool force_key_frame,
                                    EncoderClock::time_point deadline =
                                        EncoderClock::time_point::max()) = 0;
  // Returns the bitrate configured on the active encoder.
  virtual UINT32 SetBitrate(UINT32 bitrate) = 0;
  virtual const std::string& ImplementationName() const { return name; }
  const OutputKind kind;
  const std::string name;
  const std::string identity;
};

// The caller owns COM/MF startup and serializes access to each encoder.
class LiveEncoder final : public VideoEncoder {
 public:
  explicit LiveEncoder(SelectedTransform selected,
                       VideoProfile profile = kDefaultVideoProfile,
                       OutputKind kind = OutputKind::h264);
  ~LiveEncoder() override;
  LiveEncoder(const LiveEncoder&) = delete;
  LiveEncoder& operator=(const LiveEncoder&) = delete;

  UINT32 SetBitrate(UINT32 bitrate) override;
  EncodedAccessUnit Encode(
      ID3D11Texture2D* texture, UINT64 timestamp100ns, bool force_key_frame,
      EncoderClock::time_point deadline = EncoderClock::time_point::max()) override;

 private:
  MediaEventType NextEvent(EncoderClock::time_point deadline, const char* timeout_stage);
  void WaitForInput(EncoderClock::time_point deadline);

  SelectedTransform selected_;
  MftEventReader events_;
  VideoProfile profile_;
  UINT32 codec_profile_ = eAVEncH264VProfile_High;
  Av1Stream av1_;
  MFT_OUTPUT_STREAM_INFO output_info_ = {};
  UINT32 input_requests_ = 0;
  std::optional<std::string> profile_level_id_;
  bool started_ = false;
};

}  // namespace piik::capture::windows
