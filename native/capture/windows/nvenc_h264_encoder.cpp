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

constexpr char kNvencName[] = "NVIDIA NVENC H264";
constexpr char kNvencIdentity[] = "nvenc-h264";

void SetRate(NV_ENC_RC_PARAMS& rate, UINT32 bitrate, UINT32 fps) {
  rate.averageBitRate = bitrate;
  rate.maxBitRate = bitrate;
  rate.vbvBufferSize = NvEncVbvBufferBits(bitrate, fps);
  rate.vbvInitialDelay = static_cast<UINT32>(UINT64{rate.vbvBufferSize} * 9 / 10);
}

void LogSelected(const char* backend, UINT adapter, const VideoProfile& profile) {
  std::osyncstream(std::cerr) << "event=h264-backend-selected backend=" << backend
      << " adapter=" << adapter << " width=" << profile.width
      << " height=" << profile.height << " fps=" << profile.frame_rate << '\n';
}

void LogFallback(UINT adapter, const GateFailure& error) {
  auto detail = std::string(error.what());
  for (auto& c : detail) if (c == '\r' || c == '\n') c = ' ';
  std::osyncstream(std::cerr) << "event=h264-backend-fallback backend=nvenc fallback=mft"
      << " adapter=" << adapter << " stage=" << error.stage()
      << " detail=" << std::quoted(detail) << '\n';
}

std::unique_ptr<VideoEncoder> CreateMftH264(const Adapter& adapter,
    IMFDXGIDeviceManager* manager, UINT index, const VideoProfile& profile) {
  const auto encoders = EnumerateHardwareEncoders(adapter);
  return std::make_unique<LiveEncoder>(ActivateTransform(encoders, index, manager), profile);
}

// Each automatic output can recover once on the same adapter. The startup
// probe runs before wrapping so a failing NVENC cadence is retried with a
// fresh MFT probe, and a live switch always starts with an independent IDR.
class AutoNvEnc final : public VideoEncoder {
 public:
  AutoNvEnc(std::unique_ptr<NvEncH264Encoder> encoder, const Adapter& adapter,
      ComPtr<IMFDXGIDeviceManager> manager, UINT mft_index, const VideoProfile& profile)
      : VideoEncoder(OutputKind::h264, encoder->name, encoder->identity),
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
    if (!encoder_ || encoder_->identity != kNvencIdentity) throw;
    LogFallback(adapter_.index, error);
    encoder_.reset();
    encoder_ = CreateMftH264(adapter_, manager_.Get(), mft_index_, profile_);
    LogSelected("mft", adapter_.index, profile_);
  }

  std::unique_ptr<VideoEncoder> encoder_;
  const Adapter adapter_;
  const ComPtr<IMFDXGIDeviceManager> manager_;
  const UINT mft_index_;
  VideoProfile profile_;
};

}  // namespace

class NvEncH264Encoder::Session final {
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

  void Open(ID3D11Device* device, const VideoProfile& profile) {
    if (!device || !profile.width || !profile.height || !profile.frame_rate || !profile.bit_rate)
      Fail("nvenc-profile", "Invalid D3D11 device or NVENC H264 profile");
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
    init_.encodeGUID = NV_ENC_CODEC_H264_GUID;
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
    config_.profileGUID = NV_ENC_H264_PROFILE_HIGH_GUID;
    config_.frameIntervalP = 1;
    config_.gopLength = profile.gop_frames();
    auto& rate = config_.rcParams;
    rate.rateControlMode = NV_ENC_PARAMS_RC_CBR;
    rate.multiPass = NV_ENC_TWO_PASS_QUARTER_RESOLUTION;
    rate.enableAQ = 1;
    rate.aqStrength = 4;
    rate.enableTemporalAQ = 1;
    rate.enableLookahead = 0;
    rate.strictGOPTarget = 0;
    SetRate(rate, std::min<UINT32>(profile.bit_rate, kMaxVideoBitrate), profile.frame_rate);

    auto& h264 = config_.encodeCodecConfig.h264Config;
    h264.level = NV_ENC_LEVEL_H264_52;
    h264.idrPeriod = config_.gopLength;
    h264.repeatSPSPPS = 1;
    h264.disableSPSPPS = 0;
    h264.enableFillerDataInsertion = 0;
    auto& vui = h264.h264VUIParameters;
    // Use H.264 VUI codepoints for the converter's canonical SDR color space.
    static_assert(kSdrVideoColor == DXGI_COLOR_SPACE_YCBCR_STUDIO_G22_LEFT_P601);
    vui.videoSignalTypePresentFlag = 1;
    vui.videoFormat = NV_ENC_VUI_VIDEO_FORMAT_UNSPECIFIED;
    vui.videoFullRangeFlag = 0;
    vui.colourDescriptionPresentFlag = 1;
    vui.colourPrimaries = NV_ENC_VUI_COLOR_PRIMARIES_SMPTE170M;
    vui.transferCharacteristics = NV_ENC_VUI_TRANSFER_CHARACTERISTIC_BT709;
    vui.colourMatrix = NV_ENC_VUI_MATRIX_COEFFS_SMPTE170M;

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
    if (force_key_frame || !profile_level_id_)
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
    if (!bitrate) Fail("nvenc-bitrate", "NVENC H264 bitrate must be positive");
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
  std::optional<std::string> profile_level_id_;
};

NvEncH264Encoder::NvEncH264Encoder(ID3D11Device* device, const VideoProfile& profile)
    : VideoEncoder(OutputKind::h264, kNvencName, kNvencIdentity),
      session_(std::make_unique<Session>()) {
  session_->Open(device, profile);
}

NvEncH264Encoder::~NvEncH264Encoder() = default;

EncodedAccessUnit NvEncH264Encoder::Encode(ID3D11Texture2D* texture,
    UINT64 timestamp100ns, bool force_key_frame, EncoderClock::time_point deadline) {
  return session_->Encode(texture, timestamp100ns, force_key_frame, deadline);
}

UINT32 NvEncH264Encoder::SetBitrate(UINT32 bitrate) {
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

H264Backend ReadH264Backend() {
  wchar_t value[6]{};
  const auto length = GetEnvironmentVariableW(L"PIIK_WINDOWS_H264_BACKEND", value, ARRAYSIZE(value));
  if (!length) return H264Backend::automatic;
  if (length < ARRAYSIZE(value)) {
    if (_wcsicmp(value, L"auto") == 0) return H264Backend::automatic;
    if (_wcsicmp(value, L"mft") == 0) return H264Backend::mft;
    if (_wcsicmp(value, L"nvenc") == 0) return H264Backend::nvenc;
  }
  Fail("h264-backend-config", "PIIK_WINDOWS_H264_BACKEND must be auto, mft, or nvenc");
}

bool IsNvidiaAdapter(const Adapter& adapter) {
  return adapter.description.VendorId == 0x10de;
}

std::unique_ptr<VideoEncoder> CreateH264Encoder(const Adapter& adapter,
    const DeviceContext& device, UINT mft_index, VideoProfile profile,
    H264Backend backend, const H264Probe& probe) {
  profile.bit_rate = std::min<UINT32>(profile.bit_rate, kMaxVideoBitrate);
  if (backend == H264Backend::nvenc && !IsNvidiaAdapter(adapter))
    Fail("nvenc-adapter", "NVENC requires an NVIDIA adapter");
  if (backend != H264Backend::mft && IsNvidiaAdapter(adapter)) {
    try {
      auto encoder = std::make_unique<NvEncH264Encoder>(device.device.Get(), profile);
      if (probe) probe(*encoder);
      LogSelected("nvenc", adapter.index, profile);
      if (backend == H264Backend::automatic)
        return std::make_unique<AutoNvEnc>(std::move(encoder), adapter, device.manager,
            mft_index, profile);
      return encoder;
    } catch (const GateFailure& error) {
      if (backend == H264Backend::nvenc) throw;
      LogFallback(adapter.index, error);
    }
  }

  auto encoder = CreateMftH264(adapter, device.manager.Get(), mft_index, profile);
  if (probe) probe(*encoder);
  LogSelected("mft", adapter.index, profile);
  return encoder;
}

}  // namespace piik::capture::windows
