#include "nvenc_h264_encoder.h"

#include "capture_color.h"
#include "capture_output.h"
#include "nvenc_api.h"
#include "video_bounds.h"

#include <algorithm>
#include <bit>
#include <cstring>
#include <iomanip>
#include <iostream>
#include <syncstream>

namespace piik::capture::windows {
namespace {

using namespace nvenc;

const char* CodecLabel(OutputKind codec) { return codec == OutputKind::av1 ? "av1" : "h264"; }
const char* NvencName(OutputKind codec) {
  return codec == OutputKind::av1 ? "NVIDIA NVENC AV1" : "NVIDIA NVENC H264";
}
const char* NvencIdentity(OutputKind codec) {
  return codec == OutputKind::av1 ? "nvenc-av1" : "nvenc-h264";
}

void SetRate(NV_ENC_RC_PARAMS& rate, UINT32 bitrate, UINT32 fps) {
  rate.averageBitRate = bitrate;
  rate.maxBitRate = bitrate;
  rate.vbvBufferSize = NvEncVbvBufferBits(bitrate, fps);
  rate.vbvInitialDelay = static_cast<UINT32>(UINT64{rate.vbvBufferSize} * 9 / 10);
}

void LogSelected(OutputKind codec, const char* backend, UINT adapter, const VideoProfile& profile) {
  std::osyncstream(std::cerr) << "event=" << CodecLabel(codec) << "-backend-selected backend=" << backend
      << " adapter=" << adapter << " width=" << profile.width
      << " height=" << profile.height << " fps=" << profile.frame_rate << '\n';
}

void LogFallback(OutputKind codec, UINT adapter, const GateFailure& error) {
  auto detail = std::string(error.what());
  for (auto& c : detail) if (c == '\r' || c == '\n') c = ' ';
  std::osyncstream(std::cerr) << "event=" << CodecLabel(codec) << "-backend-fallback backend=nvenc fallback=mft"
      << " adapter=" << adapter << " stage=" << error.stage()
      << " detail=" << std::quoted(detail) << '\n';
}

std::unique_ptr<VideoEncoder> CreateMft(const Adapter& adapter,
    IMFDXGIDeviceManager* manager, UINT index, const VideoProfile& profile, OutputKind codec) {
  const auto encoders = EnumerateHardwareEncoders(adapter, true, codec);
  return std::make_unique<LiveEncoder>(ActivateTransform(encoders, index, manager), profile, codec);
}

// Each automatic output can recover once on the same adapter. The startup
// probe runs before wrapping so a failing NVENC cadence is retried with a
// fresh MFT probe, and a live switch always starts with an independent IDR.
class AutoNvEnc final : public VideoEncoder {
 public:
  AutoNvEnc(std::unique_ptr<NvEncEncoder> encoder, const Adapter& adapter,
      ComPtr<IMFDXGIDeviceManager> manager, UINT mft_index, const VideoProfile& profile)
      : VideoEncoder(encoder->kind, encoder->name, encoder->identity),
        encoder_(std::move(encoder)), adapter_(adapter), manager_(std::move(manager)),
        mft_index_(mft_index), profile_(profile) {}

  const std::string& ImplementationName() const override {
    return encoder_ ? encoder_->ImplementationName() : name;
  }

  EncodedAccessUnit Encode(ID3D11Texture2D* texture, UINT64 timestamp100ns,
      bool force_key_frame, EncoderClock::time_point deadline) override {
    try {
      return encoder_->Encode(texture, timestamp100ns, force_key_frame, deadline);
    } catch (const GateFailure& error) {
      RequireEncoderTime(deadline);
      SwitchToMft(error);
      return encoder_->Encode(texture, timestamp100ns, true, deadline);
    }
  }

  UINT32 SetBitrate(UINT32 bitrate) override {
    try {
      profile_.bit_rate = encoder_->SetBitrate(bitrate);
    } catch (const GateFailure& error) {
      SwitchToMft(error);
    }
    return profile_.bit_rate;
  }

 private:
  void SwitchToMft(const GateFailure& error) {
    if (!encoder_ || encoder_->identity != NvencIdentity(kind)) throw;
    LogFallback(kind, adapter_.index, error);
    encoder_.reset();
    encoder_ = CreateMft(adapter_, manager_.Get(), mft_index_, profile_, kind);
    LogSelected(kind, "mft", adapter_.index, profile_);
  }

  std::unique_ptr<VideoEncoder> encoder_;
  const Adapter adapter_;
  const ComPtr<IMFDXGIDeviceManager> manager_;
  const UINT mft_index_;
  VideoProfile profile_;
};

}  // namespace

class NvEncEncoder::Session final {
 public:
  ~Session() {
    if (encoder_) {
      if (locked_) api_.nvEncUnlockBitstream(encoder_, output_);
      if (mapped_) api_.nvEncUnmapInputResource(encoder_, mapped_);
      if (registered_) api_.nvEncUnregisterResource(encoder_, registered_);
      if (output_) api_.nvEncDestroyBitstreamBuffer(encoder_, output_);
      api_.nvEncDestroyEncoder(encoder_);
    }
    texture_.Reset();
    device_.Reset();
    if (library_) FreeLibrary(library_);
  }

  void Open(ID3D11Device* device, const VideoProfile& profile, OutputKind codec) {
    if (!device || !profile.width || !profile.height || !profile.frame_rate || !profile.bit_rate ||
        (codec != OutputKind::h264 && codec != OutputKind::av1))
      Fail("nvenc-profile", "Invalid D3D11 device or NVENC profile");
    codec_ = codec;
    device_ = device;
    library_ = LoadLibraryExW(L"nvEncodeAPI64.dll", nullptr, LOAD_LIBRARY_SEARCH_SYSTEM32);
    if (!library_)
      Check(HRESULT_FROM_WIN32(GetLastError()), "nvenc-load");

    // FARPROC and these entry points are pointers to functions with the same
    // Windows calling convention. MSVC warns on reinterpret_cast of FARPROC.
    const auto get_max_version = std::bit_cast<GetMaxSupportedVersion>(
        GetProcAddress(library_, "NvEncodeAPIGetMaxSupportedVersion"));
    const auto create = std::bit_cast<CreateInstance>(
        GetProcAddress(library_, "NvEncodeAPICreateInstance"));
    if (!get_max_version || !create)
      Fail("nvenc-api-exports", "The NVIDIA driver lacks the required NVENC API exports");
    uint32_t version = 0;
    Require(get_max_version(&version), "nvenc-api-version");
    if (version < ((NVENCAPI_MAJOR_VERSION << 4) | NVENCAPI_MINOR_VERSION))
      Fail("nvenc-api-version", "The NVIDIA driver does not support NVENC API 12.1");

    api_.version = NV_ENCODE_API_FUNCTION_LIST_VER;
    Require(create(&api_), "nvenc-api-create");

    NV_ENC_OPEN_ENCODE_SESSION_EX_PARAMS open{};
    open.version = NV_ENC_OPEN_ENCODE_SESSION_EX_PARAMS_VER;
    open.deviceType = NV_ENC_DEVICE_TYPE_DIRECTX;
    open.device = device_.Get();
    open.apiVersion = NVENCAPI_VERSION;
    Require(api_.nvEncOpenEncodeSessionEx(&open, &encoder_), "nvenc-open-session");

    init_.version = NV_ENC_INITIALIZE_PARAMS_VER;
    // A GPU without AV1 encoding rejects the AV1 preset or initialization below.
    init_.encodeGUID = codec_ == OutputKind::av1 ? NV_ENC_CODEC_AV1_GUID : NV_ENC_CODEC_H264_GUID;
    init_.presetGUID = NV_ENC_PRESET_P5_GUID;
    init_.tuningInfo = NV_ENC_TUNING_INFO_LOW_LATENCY;
    init_.encodeWidth = init_.darWidth = profile.width;
    init_.encodeHeight = init_.darHeight = profile.height;
    init_.frameRateNum = profile.frame_rate;
    init_.frameRateDen = 1;
    init_.enablePTD = 1;
    init_.enableEncodeAsync = 0;

    NV_ENC_PRESET_CONFIG preset{};
    preset.version = NV_ENC_PRESET_CONFIG_VER;
    preset.presetCfg.version = NV_ENC_CONFIG_VER;
    Require(api_.nvEncGetEncodePresetConfigEx(encoder_, init_.encodeGUID,
        init_.presetGUID, init_.tuningInfo, &preset), "nvenc-preset");
    config_ = preset.presetCfg;
    config_.profileGUID = codec_ == OutputKind::av1 ? NV_ENC_AV1_PROFILE_MAIN_GUID
                                                     : NV_ENC_H264_PROFILE_HIGH_GUID;
    config_.frameIntervalP = 1;
    config_.gopLength = profile.gop_frames();
    auto& rate = config_.rcParams;
    rate.rateControlMode = NV_ENC_PARAMS_RC_CBR;
    rate.multiPass = NV_ENC_TWO_PASS_QUARTER_RESOLUTION;
    rate.enableAQ = 1;
    rate.aqStrength = 4;
    // Temporal AQ is documented for H.264/HEVC; AV1 keeps spatial AQ only.
    rate.enableTemporalAQ = codec_ == OutputKind::h264 ? 1 : 0;
    rate.enableLookahead = 0;
    rate.strictGOPTarget = 0;
    SetRate(rate, std::min<UINT32>(profile.bit_rate, kMaxVideoBitrate), profile.frame_rate);

    // Both codecs use the converter's canonical SDR color space.
    static_assert(kSdrVideoColor == DXGI_COLOR_SPACE_YCBCR_STUDIO_G22_LEFT_P601);
    if (codec_ == OutputKind::av1) {
      auto& av1 = config_.encodeCodecConfig.av1Config;
      av1.level = NV_ENC_LEVEL_AV1_AUTOSELECT;
      av1.tier = NV_ENC_TIER_AV1_0;
      av1.outputAnnexBFormat = 0;
      av1.disableSeqHdr = 0;
      av1.repeatSeqHdr = 1;
      av1.enableIntraRefresh = 0;
      av1.chromaFormatIDC = 1;
      av1.enableBitstreamPadding = 0;
      av1.inputPixelBitDepthMinus8 = 0;
      av1.pixelBitDepthMinus8 = 0;
      av1.idrPeriod = config_.gopLength;
      av1.maxTemporalLayersMinus1 = 0;
      av1.colorPrimaries = NV_ENC_VUI_COLOR_PRIMARIES_SMPTE170M;
      av1.transferCharacteristics = NV_ENC_VUI_TRANSFER_CHARACTERISTIC_BT709;
      av1.matrixCoefficients = NV_ENC_VUI_MATRIX_COEFFS_SMPTE170M;
      av1.colorRange = 0;
      // Left-sited 4:2:0: horizontally collocated with luma, between rows.
      av1.chromaSamplePosition = 1;
    } else {
      auto& h264 = config_.encodeCodecConfig.h264Config;
      h264.level = NV_ENC_LEVEL_H264_52;
      h264.idrPeriod = config_.gopLength;
      h264.repeatSPSPPS = 1;
      h264.disableSPSPPS = 0;
      h264.enableFillerDataInsertion = 0;
      auto& vui = h264.h264VUIParameters;
      vui.videoSignalTypePresentFlag = 1;
      vui.videoFormat = NV_ENC_VUI_VIDEO_FORMAT_UNSPECIFIED;
      vui.videoFullRangeFlag = 0;
      vui.colourDescriptionPresentFlag = 1;
      vui.colourPrimaries = NV_ENC_VUI_COLOR_PRIMARIES_SMPTE170M;
      vui.transferCharacteristics = NV_ENC_VUI_TRANSFER_CHARACTERISTIC_BT709;
      vui.colourMatrix = NV_ENC_VUI_MATRIX_COEFFS_SMPTE170M;
    }

    init_.encodeConfig = &config_;
    Require(api_.nvEncInitializeEncoder(encoder_, &init_), "nvenc-initialize");
    NV_ENC_CREATE_BITSTREAM_BUFFER create_output{};
    create_output.version = NV_ENC_CREATE_BITSTREAM_BUFFER_VER;
    Require(api_.nvEncCreateBitstreamBuffer(encoder_, &create_output), "nvenc-create-bitstream");
    output_ = create_output.bitstreamBuffer;
  }

  EncodedAccessUnit Encode(ID3D11Texture2D* texture, UINT64 timestamp100ns,
      bool force_key_frame, EncoderClock::time_point deadline) {
    RequireEncoderTime(deadline);
    if (!texture) Fail("nvenc-input", "The NV12 texture is unavailable");

    // FrameConverter normally produces a fresh texture. Its registration lives
    // for one synchronous encode, including when the caller reuses a surface.
    texture_ = texture;
    NV_ENC_REGISTER_RESOURCE resource{};
    resource.version = NV_ENC_REGISTER_RESOURCE_VER;
    resource.resourceType = NV_ENC_INPUT_RESOURCE_TYPE_DIRECTX;
    resource.resourceToRegister = texture;
    resource.width = init_.encodeWidth;
    resource.height = init_.encodeHeight;
    resource.bufferFormat = NV_ENC_BUFFER_FORMAT_NV12;
    resource.bufferUsage = NV_ENC_INPUT_IMAGE;
    Require(api_.nvEncRegisterResource(encoder_, &resource), "nvenc-register-input");
    registered_ = resource.registeredResource;

    NV_ENC_MAP_INPUT_RESOURCE map{};
    map.version = NV_ENC_MAP_INPUT_RESOURCE_VER;
    map.registeredResource = registered_;
    Require(api_.nvEncMapInputResource(encoder_, &map), "nvenc-map-input");
    mapped_ = map.mappedResource;

    NV_ENC_PIC_PARAMS picture{};
    picture.version = NV_ENC_PIC_PARAMS_VER;
    picture.pictureStruct = NV_ENC_PIC_STRUCT_FRAME;
    picture.inputBuffer = mapped_;
    picture.bufferFmt = map.mappedBufferFmt;
    picture.inputWidth = init_.encodeWidth;
    picture.inputHeight = init_.encodeHeight;
    picture.inputTimeStamp = timestamp100ns;
    picture.outputBitstream = output_;
    const bool started = codec_ == OutputKind::av1 ? av1_.started() : !!profile_level_id_;
    if (force_key_frame || !started)
      picture.encodePicFlags = NV_ENC_PIC_FLAG_FORCEIDR | NV_ENC_PIC_FLAG_OUTPUT_SPSPPS;
    Require(api_.nvEncEncodePicture(encoder_, &picture), "nvenc-encode");

    NV_ENC_LOCK_BITSTREAM lock{};
    lock.version = NV_ENC_LOCK_BITSTREAM_VER;
    lock.outputBitstream = output_;
    Require(api_.nvEncLockBitstream(encoder_, &lock), "nvenc-lock-bitstream");
    locked_ = true;
    if (!lock.bitstreamBufferPtr || !lock.bitstreamSizeInBytes ||
        lock.bitstreamSizeInBytes > kMaxProductAccessUnitBytes)
      Fail("output-buffer-bounds", "NVENC output size is empty or unbounded");
    if (lock.outputTimeStamp != timestamp100ns)
      Fail("output-order", "NVENC changed or reordered a live timestamp");
    const auto* begin = static_cast<const UINT8*>(lock.bitstreamBufferPtr);
    std::vector<UINT8> bytes(begin, begin + lock.bitstreamSizeInBytes);
    Require(api_.nvEncUnlockBitstream(encoder_, output_), "nvenc-unlock-bitstream");
    locked_ = false;
    Require(api_.nvEncUnmapInputResource(encoder_, mapped_), "nvenc-unmap-input");
    mapped_ = nullptr;
    Require(api_.nvEncUnregisterResource(encoder_, registered_), "nvenc-unregister-input");
    registered_ = nullptr;
    texture_.Reset();

    if (codec_ == OutputKind::av1) {
      const bool key = av1_.Normalize(bytes);
      if (picture.encodePicFlags && !key)
        Fail("bitstream-recovery-unit", "NVENC did not emit the requested AV1 key frame");
      RequireEncoderTime(deadline);
      return {timestamp100ns, key, std::move(bytes)};
    }
    StripH264Filler(bytes);
    const auto nal = InspectAnnexB(bytes);
    if (!nal.annex_b) Fail("bitstream-annexb", "NVENC output is not Annex-B H264");
    const bool recovery = nal.sps && nal.pps && nal.idr;
    if ((picture.encodePicFlags || nal.idr) && (!recovery || !nal.profile_level_id))
      Fail("bitstream-recovery-unit", "NVENC IDR lacks SPS, PPS, or IDR");
    if (nal.profile_level_id) {
      if (!nal.profile_level_id->starts_with("64") || !SupportsH264ProfileLevelId(*nal.profile_level_id))
        Fail("bitstream-profile", "NVENC emitted an unsupported H264 profile or level");
      if (profile_level_id_ && profile_level_id_ != nal.profile_level_id)
        Fail("bitstream-profile-change", "NVENC changed SPS profile");
      profile_level_id_ = nal.profile_level_id;
    }

    RequireEncoderTime(deadline);
    return {timestamp100ns, recovery, std::move(bytes)};
  }

  UINT32 SetBitrate(UINT32 bitrate) {
    if (!bitrate) Fail("nvenc-bitrate", "NVENC bitrate must be positive");
    bitrate = std::min<UINT32>(bitrate, kMaxVideoBitrate);
    if (bitrate == config_.rcParams.averageBitRate) return bitrate;
    auto next = config_;
    SetRate(next.rcParams, bitrate, init_.frameRateNum);
    NV_ENC_RECONFIGURE_PARAMS reconfigure{};
    reconfigure.version = NV_ENC_RECONFIGURE_PARAMS_VER;
    reconfigure.reInitEncodeParams = init_;
    reconfigure.reInitEncodeParams.encodeConfig = &next;
    Require(api_.nvEncReconfigureEncoder(encoder_, &reconfigure), "nvenc-reconfigure");
    config_ = next;
    return bitrate;
  }

 private:
  void Require(NVENCSTATUS status, const char* stage) const {
    if (status == NV_ENC_SUCCESS) return;
    const char* detail = encoder_ && api_.nvEncGetLastErrorString
        ? api_.nvEncGetLastErrorString(encoder_) : nullptr;
    std::string message = "NVENC status " + std::to_string(status);
    if (detail && *detail) message += std::string(" (") + detail + ')';
    Fail(stage, message);
  }

  HMODULE library_ = nullptr;
  ComPtr<ID3D11Device> device_;
  ComPtr<ID3D11Texture2D> texture_;
  NV_ENCODE_API_FUNCTION_LIST api_{};
  NV_ENC_INITIALIZE_PARAMS init_{};
  NV_ENC_CONFIG config_{};
  void* encoder_ = nullptr;
  NV_ENC_OUTPUT_PTR output_ = nullptr;
  NV_ENC_REGISTERED_PTR registered_ = nullptr;
  NV_ENC_INPUT_PTR mapped_ = nullptr;
  bool locked_ = false;
  OutputKind codec_ = OutputKind::h264;
  std::optional<std::string> profile_level_id_;
  Av1Stream av1_;
};

NvEncEncoder::NvEncEncoder(ID3D11Device* device, const VideoProfile& profile, OutputKind codec)
    : VideoEncoder(codec, NvencName(codec), NvencIdentity(codec)),
      session_(std::make_unique<Session>()) {
  session_->Open(device, profile, codec);
}

NvEncEncoder::~NvEncEncoder() = default;

EncodedAccessUnit NvEncEncoder::Encode(ID3D11Texture2D* texture,
    UINT64 timestamp100ns, bool force_key_frame, EncoderClock::time_point deadline) {
  return session_->Encode(texture, timestamp100ns, force_key_frame, deadline);
}

UINT32 NvEncEncoder::SetBitrate(UINT32 bitrate) {
  return session_->SetBitrate(bitrate);
}

void StripH264Filler(std::vector<UINT8>& bytes) {
  size_t write = 0, keep = 0;
  const auto copy = [&](size_t end) {
    const size_t size = end - keep;
    if (write != keep && size != 0)
      std::memmove(bytes.data() + write, bytes.data() + keep, size);
    write += size;
  };
  for (auto start = FindStartCode(bytes, 0); start;) {
    const size_t nal = start->first + start->second;
    const auto next = FindStartCode(bytes, nal);
    const size_t end = next ? next->first : bytes.size();
    if (nal < end && (bytes[nal] & 0x1f) == 12) {
      copy(start->first);
      keep = end;
    }
    start = next;
  }
  if (keep == 0) return;
  copy(bytes.size());
  bytes.resize(write);
}

EncoderBackend ReadEncoderBackend(OutputKind codec) {
  const bool av1 = codec == OutputKind::av1;
  wchar_t value[9]{};
  const auto length = GetEnvironmentVariableW(
      av1 ? L"PIIK_WINDOWS_AV1_BACKEND" : L"PIIK_WINDOWS_H264_BACKEND", value, ARRAYSIZE(value));
  if (!length) return EncoderBackend::automatic;
  if (length < ARRAYSIZE(value)) {
    if (_wcsicmp(value, L"auto") == 0) return EncoderBackend::automatic;
    if (_wcsicmp(value, L"mft") == 0) return EncoderBackend::mft;
    if (_wcsicmp(value, L"nvenc") == 0) return EncoderBackend::nvenc;
    if (av1 && _wcsicmp(value, L"software") == 0) return EncoderBackend::software;
  }
  if (av1) Fail("av1-backend-config", "PIIK_WINDOWS_AV1_BACKEND must be auto, mft, nvenc, or software");
  Fail("h264-backend-config", "PIIK_WINDOWS_H264_BACKEND must be auto, mft, or nvenc");
}

bool IsNvidiaAdapter(const Adapter& adapter) {
  return adapter.description.VendorId == 0x10de;
}

std::unique_ptr<VideoEncoder> CreateHardwareEncoder(const Adapter& adapter,
    const DeviceContext& device, UINT mft_index, VideoProfile profile,
    EncoderBackend backend, OutputKind codec, const EncoderProbe& probe) {
  if (backend == EncoderBackend::software)
    Fail("encoder-backend", "The software AV1 test backend is not a hardware encoder");
  profile.bit_rate = std::min<UINT32>(profile.bit_rate, kMaxVideoBitrate);
  if (backend == EncoderBackend::nvenc && !IsNvidiaAdapter(adapter))
    Fail("nvenc-adapter", "NVENC requires an NVIDIA adapter");
  if (backend != EncoderBackend::mft && IsNvidiaAdapter(adapter)) {
    try {
      auto encoder = std::make_unique<NvEncEncoder>(device.device.Get(), profile, codec);
      if (probe) probe(*encoder);
      LogSelected(codec, "nvenc", adapter.index, profile);
      if (backend == EncoderBackend::automatic)
        return std::make_unique<AutoNvEnc>(std::move(encoder), adapter, device.manager,
            mft_index, profile);
      return encoder;
    } catch (const GateFailure& error) {
      if (backend == EncoderBackend::nvenc) throw;
      LogFallback(codec, adapter.index, error);
    }
  }

  auto encoder = CreateMft(adapter, device.manager.Get(), mft_index, profile, codec);
  if (probe) probe(*encoder);
  LogSelected(codec, "mft", adapter.index, profile);
  return encoder;
}

}  // namespace piik::capture::windows
