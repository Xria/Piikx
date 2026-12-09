#include "publisher_core.h"

#include <IAgoraMediaEngine.h>
#include <IAgoraRtcEngine.h>
#include <fcntl.h>
#include <io.h>

#include <atomic>
#include <chrono>
#include <cstring>
#include <filesystem>
#include <system_error>
#include <thread>

namespace {

using namespace piik::agora_publish;
using namespace agora::rtc;

int64_t NowMs() {
  return std::chrono::duration_cast<std::chrono::milliseconds>(
      std::chrono::steady_clock::now().time_since_epoch()).count();
}

// Local debugging only: an existing absolute directory named by
// PIIK_AGORA_SDK_LOG_DIR receives the SDK's own INFO log. Unset keeps the SDK silent.
std::string SdkLogFile() {
  std::wstring value(32768, L'\0');
  const DWORD length = GetEnvironmentVariableW(L"PIIK_AGORA_SDK_LOG_DIR", value.data(),
                                               static_cast<DWORD>(value.size()));
  if (length == 0 || length >= value.size()) return {};
  value.resize(length);
  const std::filesystem::path directory(value);
  std::error_code error;
  if (!directory.is_absolute() || !std::filesystem::is_directory(directory, error)) return {};
  const auto file = (directory / L"agorasdk.log").u8string();
  return {reinterpret_cast<const char*>(file.data()), file.size()};
}

class Events final : public IRtcEngineEventHandler {
 public:
  PublisherCore* core = nullptr;

  void onJoinChannelSuccess(const char*, uid_t, int) override {
    core->onJoinChannelSuccess(NowMs());
  }
  void onConnectionStateChanged(CONNECTION_STATE_TYPE state,
                                CONNECTION_CHANGED_REASON_TYPE reason) override {
    core->onConnectionStateChanged(state, reason);
  }
  void onUplinkNetworkInfoUpdated(const UplinkNetworkInfo& info) override {
    if (info.video_encoder_target_bitrate_bps >= 0) {
      core->onUplinkNetworkInfoUpdated(static_cast<uint32_t>(info.video_encoder_target_bitrate_bps), NowMs());
    }
  }
  void onIntraRequestReceived() override { core->onIntraRequestReceived(NowMs()); }
  void onTokenPrivilegeWillExpire(const char*) override { core->onTokenPrivilegeWillExpire(); }
  void onRequestToken() override { core->onRequestToken(); }
  void onRenewTokenResult(const char*, RENEW_TOKEN_ERROR_CODE code) override {
    if (code != RENEW_TOKEN_SUCCESS) core->onError("renew-token-result", code);
  }
  void onEncryptionError(ENCRYPTION_ERROR_TYPE code) override { core->onEncryptionError(code); }
  void onRtcStats(const RtcStats& stats) override {
    core->onRtcStats({stats.txVideoKBitRate, stats.txAudioKBitRate, stats.txPacketLossRate,
                      stats.lastmileDelay, stats.gatewayRtt});
  }
  void onError(int code, const char*) override { core->onError("sdk", code); }

  // Publish-state evidence for the App log; the channel name stays here.
  void onVideoPublishStateChanged(VIDEO_SOURCE_TYPE source, const char*, STREAM_PUBLISH_STATE oldState,
                                  STREAM_PUBLISH_STATE newState, int elapseSinceLastState) override {
    core->onDiagnostic("video-publish-state", {{"source", source}, {"oldState", oldState},
                                               {"newState", newState}, {"elapsedMs", elapseSinceLastState}});
  }
  void onAudioPublishStateChanged(const char*, STREAM_PUBLISH_STATE oldState, STREAM_PUBLISH_STATE newState,
                                  int elapseSinceLastState) override {
    core->onDiagnostic("audio-publish-state", {{"oldState", oldState}, {"newState", newState},
                                               {"elapsedMs", elapseSinceLastState}});
  }
  void onLocalVideoStateChanged(VIDEO_SOURCE_TYPE source, LOCAL_VIDEO_STREAM_STATE state,
                                LOCAL_VIDEO_STREAM_REASON reason) override {
    core->onDiagnostic("local-video-state", {{"source", source}, {"state", state}, {"reason", reason}});
  }
  void onFirstLocalVideoFramePublished(VIDEO_SOURCE_TYPE source, int elapsed) override {
    core->onDiagnostic("first-local-video-frame-published", {{"source", source}, {"elapsedMs", elapsed}});
  }
  void onFirstLocalAudioFramePublished(int elapsed) override {
    core->onDiagnostic("first-local-audio-frame-published", {{"elapsedMs", elapsed}});
  }
};

class AgoraSdkBackend final : public AgoraBackend {
 public:
  Events events;

  BackendResult initializeAndJoin(const StartConfig& config) override {
    engine_ = createAgoraRtcEngine();
    if (!engine_) return {-1, "create-engine"};

    RtcEngineContext context;
    context.appId = config.appId.c_str();
    context.eventHandler = &events;
    context.channelProfile = agora::CHANNEL_PROFILE_LIVE_BROADCASTING;
    sdkLogFile_ = SdkLogFile();
    context.logConfig.filePath = sdkLogFile_.empty() ? nullptr : sdkLogFile_.c_str();
    context.logConfig.fileSizeInKB = 10240;
    context.logConfig.level = sdkLogFile_.empty() ? agora::commons::LOG_LEVEL::LOG_LEVEL_NONE
                                                  : agora::commons::LOG_LEVEL::LOG_LEVEL_INFO;
    events.core->onDiagnostic("sdk-log", {{"enabled", sdkLogFile_.empty() ? 0 : 1}});
    context.autoRegisterAgoraExtensions = false;
    if (const int code = engine_->initialize(context)) return {code, "initialize"};
    if (const int code = engine_->enableVideo()) return {code, "enable-video"};

    void* media = nullptr;
    if (const int code = engine_->queryInterface(AGORA_IID_MEDIA_ENGINE, &media)) {
      return {code, "media-engine"};
    }
    if (!media) return {-1, "media-engine"};
    media_ = static_cast<agora::media::IMediaEngine*>(media);

    if (config.audio) {
      if (const auto result = configureAudio(config.audioBitrate); result.code) return result;
    }

    SenderOptions sender;
    sender.codecType = VIDEO_CODEC_H264;
    sender.ccMode = CC_ENABLED;
    sender.targetBitrate = config.targetBitrateKbps;
    if (const int code = media_->setExternalVideoSource(true, false, agora::media::ENCODED_VIDEO_FRAME, sender)) {
      return {code, "external-video-source"};
    }

    EncryptionConfig encryption;
    encryption.encryptionMode = AES_128_GCM2;
    encryption.encryptionKey = config.encryptionSecret.c_str();
    std::ranges::copy(config.encryptionSaltBytes, encryption.encryptionKdfSalt);
    const int encryptionCode = engine_->enableEncryption(true, encryption);
    SecureZeroBytes(encryption.encryptionKdfSalt, sizeof encryption.encryptionKdfSalt);
    if (encryptionCode) return {encryptionCode, "encryption"};

    auto options = publishOptions(true, config.audio);
    options.clientRoleType = CLIENT_ROLE_BROADCASTER;
    options.enableAudioRecordingOrPlayout = false;
    options.publishCameraTrack = false;
    options.publishMicrophoneTrack = false;
    options.publishScreenTrack = false;
    options.publishCustomVideoTrack = false;
    options.autoSubscribeAudio = false;
    options.autoSubscribeVideo = false;
    const int code = engine_->joinChannel(config.token.c_str(), config.channel.c_str(), config.uid, options);
    joinRequested_ = code == 0;
    return {code, "join"};
  }

  int pushVideo(const uint8_t* data, size_t size, bool keyFrame, int64_t captureTimeMs,
                uint32_t width, uint32_t height, uint32_t fps) override {
    EncodedVideoFrameInfo info;
    info.codecType = VIDEO_CODEC_H264;
    info.width = static_cast<int>(width);
    info.height = static_cast<int>(height);
    info.framesPerSecond = static_cast<int>(fps);
    info.frameType = keyFrame ? VIDEO_FRAME_TYPE_KEY_FRAME : VIDEO_FRAME_TYPE_DELTA_FRAME;
    info.captureTimeMs = captureTimeMs;
    info.decodeTimeMs = captureTimeMs;
    // Each pipe frame already carries one complete Annex B access unit.
    return media_->pushEncodedVideoImage(data, size, info);
  }

  int pushAudio10ms(const uint8_t* data, size_t size, int64_t renderTimeMs) override {
    if (size != kAudio10msBytes) return -1;
    using Observer = agora::media::IAudioFrameObserverBase;
    Observer::AudioFrame frame;
    frame.type = Observer::FRAME_TYPE_PCM16;
    frame.samplesPerChannel = 480;
    frame.bytesPerSample = TWO_BYTES_PER_SAMPLE;
    frame.channels = 2;
    frame.samplesPerSec = 48000;
    frame.buffer = const_cast<uint8_t*>(data);
    frame.renderTimeMs = renderTimeMs;
    return media_->pushAudioFrame(&frame, audioTrack_);
  }

  int renewToken(const std::string& token) override { return engine_->renewToken(token.c_str()); }

  int setPublished(bool videoPublished, bool audioPublished) override {
    return engine_->updateChannelMediaOptions(publishOptions(videoPublished, audioPublished));
  }

  void leaveAndRelease() override {
    if (!engine_) return;
    if (joinRequested_) engine_->leaveChannel();
    if (audioTrack_ != kInvalidAudioTrack) media_->destroyCustomAudioTrack(audioTrack_);
    if (media_) media_->release();
    IRtcEngine::release();
    engine_ = nullptr;
  }

 private:
  static constexpr track_id_t kInvalidAudioTrack = static_cast<track_id_t>(AUDIO_TRACK_INVALID);

  BackendResult configureAudio(uint32_t bitrate) {
    if (const int code = engine_->enableAudio()) return {code, "enable-audio"};
    const auto profile = bitrate != 0 && bitrate <= 80000
        ? AUDIO_PROFILE_MUSIC_STANDARD_STEREO : AUDIO_PROFILE_MUSIC_HIGH_QUALITY_STEREO;
    if (const int code = engine_->setAudioProfile(profile)) return {code, "audio-profile"};
    if (const int code = engine_->setAudioScenario(AUDIO_SCENARIO_GAME_STREAMING)) {
      return {code, "audio-scenario"};
    }
    AdvancedAudioOptions advanced;
    advanced.audioProcessingChannels = 2;
    if (const int code = engine_->setAdvancedAudioOptions(advanced)) return {code, "audio-stereo"};

    AudioTrackConfig options;
    options.enableLocalPlayback = false;
    audioTrack_ = media_->createCustomAudioTrack(AUDIO_TRACK_MIXABLE, options);
    if (audioTrack_ == kInvalidAudioTrack) return {-1, "create-audio-track"};
    return {};
  }

  ChannelMediaOptions publishOptions(bool video, bool audio) const {
    ChannelMediaOptions options;
    options.publishEncodedVideoTrack = video;
    options.publishCustomAudioTrack = audio;
    if (audio) options.publishCustomAudioTrackId = static_cast<int>(audioTrack_);
    return options;
  }

  IRtcEngine* engine_ = nullptr;
  agora::media::IMediaEngine* media_ = nullptr;
  track_id_t audioTrack_ = kInvalidAudioTrack;
  bool joinRequested_ = false;
  std::string sdkLogFile_;
};

struct Output {
  std::mutex mutex;
  std::atomic<bool> failed = false;

  static void emit(Type type, std::string_view json, void* context) {
    auto& output = *static_cast<Output*>(context);
    std::lock_guard lock(output.mutex);
    if (!output.failed && !WriteFrame(stdout, type, json)) output.failed = true;
  }
};

}  // namespace

int main(int argc, char** argv) {
  if (argc == 2 && std::strcmp(argv[1], "--probe") == 0) {
    std::puts(R"({"protocol":1,"helper":"piik-agora-publish"})");
    return 0;
  }
  if (argc != 1 || !SetDefaultDllDirectories(LOAD_LIBRARY_SEARCH_APPLICATION_DIR | LOAD_LIBRARY_SEARCH_SYSTEM32) ||
      _setmode(_fileno(stdin), _O_BINARY) == -1 || _setmode(_fileno(stdout), _O_BINARY) == -1 ||
      std::setvbuf(stdin, nullptr, _IONBF, 0) != 0) {
    return 1;
  }

  Output output;
  AgoraSdkBackend backend;
  PublisherCore core(backend, &Output::emit, &output);
  backend.events.core = &core;
  std::jthread ticker([&](std::stop_token stop) {
    while (!stop.stop_requested()) {
      std::this_thread::sleep_for(std::chrono::milliseconds(100));
      if (!stop.stop_requested()) core.tick(NowMs());
    }
  });

  while (!core.failed() && !output.failed) {
    Frame frame;
    const auto result = ReadFrame(stdin, frame);
    if (result == ReadResult::Invalid) core.fail("read-frame");
    if (result != ReadResult::Frame) break;
    core.handle(frame);
    if (frame.header.type == Type::Stop) break;
  }

  ticker.request_stop();
  core.stop();
  return core.failed() || output.failed ? 1 : 0;
}
