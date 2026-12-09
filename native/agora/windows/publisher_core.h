#pragma once

#include "protocol.h"

#include <algorithm>
#include <chrono>
#include <initializer_list>
#include <limits>
#include <mutex>
#include <optional>
#include <utility>

namespace piik::agora_publish {

constexpr size_t kAudio10msBytes = 1920;

// NAL unit types of an Annex B access unit, for the first-push diagnostic.
inline std::string AnnexBNalTypes(const uint8_t* data, size_t size, size_t limit = 12) {
  std::string types;
  size_t count = 0;
  for (size_t i = 0; i + 3 < size && count < limit; ++i) {
    if (data[i] != 0 || data[i + 1] != 0 || data[i + 2] != 1) continue;
    if (!types.empty()) types += ',';
    types += std::to_string(data[i + 3] & 0x1f);
    ++count;
    i += 2;
  }
  return types;
}

struct StartConfig {
  std::string appId, channel, token, encryptionSecret;
  std::array<uint8_t, 32> encryptionSaltBytes{};
  uint32_t uid = 0, width = 0, height = 0, fps = 0, audioBitrate = 0;
  int targetBitrateKbps = 0;
  bool audio = false, paused = false;

  ~StartConfig() {
    SecureZeroString(appId);
    SecureZeroString(channel);
    SecureZeroString(token);
    SecureZeroString(encryptionSecret);
    SecureZeroBytes(encryptionSaltBytes.data(), encryptionSaltBytes.size());
    SecureZeroBytes(&uid, sizeof uid);
  }
};

inline bool DecodeSalt(std::string_view text, std::array<uint8_t, 32>& bytes) {
  constexpr std::string_view alphabet =
      "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
  if (text.size() != 44 || text.back() != '=') return false;
  uint32_t bits = 0;
  unsigned count = 0;
  size_t next = 0;
  for (char ch : text.substr(0, 43)) {
    const auto digit = alphabet.find(ch);
    if (digit == std::string_view::npos) return false;
    bits = (bits << 6) | static_cast<uint32_t>(digit);
    count += 6;
    if (count >= 8) {
      count -= 8;
      bytes[next++] = static_cast<uint8_t>(bits >> count);
    }
  }
  return (bits & 3) == 0;  // Two unused low bits in the final Base64 digit.
}

inline bool ValidToken(std::string_view token) {
  return !token.empty() && token.size() <= 2048 && token.find('\0') == std::string_view::npos;
}

inline bool ParseStart(std::string_view text, StartConfig& config) {
  JsonObject json;
  if (!json.parse(text)) return false;
  const auto* appId = json.string("appId");
  const auto* channel = json.string("channel");
  const auto* token = json.string("token");
  const auto* secret = json.string("encryptionSecret");
  const auto* salt = json.string("encryptionSalt");
  constexpr std::string_view channelChars =
      "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_!#$%&()+/:;<=.?@[]^{}|~ -";
  const auto hex = [](char ch) { return HexDigit(ch) >= 0; };
  int64_t bitrate = 0;
  if (!appId || appId->size() != 32 || !std::ranges::all_of(*appId, hex) ||
      !channel || channel->empty() || channel->size() > 64 ||
      channel->find_first_not_of(channelChars) != std::string::npos ||
      !token || !ValidToken(*token) ||
      !secret || secret->size() != 48 || !std::ranges::all_of(*secret, hex) ||
      !salt || !DecodeSalt(*salt, config.encryptionSaltBytes) ||
      !json.integer("uid", config.uid) || config.uid == 0 ||
      !json.integer("targetBitrateKbps", bitrate) ||
      !json.integer("width", config.width) || !json.integer("height", config.height) ||
      !json.integer("fps", config.fps) || !json.integer("audioBitrate", config.audioBitrate) ||
      !json.boolean("audio", config.audio) || !json.boolean("paused", config.paused)) {
    return false;
  }
  config.appId = *appId;
  config.channel = *channel;
  config.token = *token;
  config.encryptionSecret = *secret;
  config.targetBitrateKbps = static_cast<int>(std::clamp<int64_t>(bitrate, 100, 50000));
  return true;
}

struct BackendResult {
  int code = 0;
  std::string_view stage{};
};

class AgoraBackend {
 public:
  virtual ~AgoraBackend() = default;
  virtual BackendResult initializeAndJoin(const StartConfig& config) = 0;
  virtual int pushVideo(const uint8_t* data, size_t size, bool keyFrame, int64_t captureTimeMs,
                        uint32_t width, uint32_t height, uint32_t fps) = 0;
  virtual int pushAudio10ms(const uint8_t* data, size_t size, int64_t renderTimeMs) = 0;
  virtual int renewToken(const std::string& token) = 0;
  virtual int setPublished(bool videoPublished, bool audioPublished) = 0;
  virtual void leaveAndRelease() = 0;
};

struct RtcSnapshot {
  int txVideoKBitRate = 0, txAudioKBitRate = 0, txPacketLossRate = 0;
  int lastmileDelay = 0, gatewayRtt = 0;
};

class PublisherCore {
 public:
  using Emit = void (*)(Type, std::string_view, void*);
  using DiagnosticField = std::pair<std::string_view, int64_t>;

  PublisherCore(AgoraBackend& backend, Emit emit, void* output)
      : backend_(backend), emit_(emit), output_(output) {}

  // The reader owns backend calls. SDK callbacks and tick only take the state
  // lock, so a backend call can synchronously invoke a callback during teardown.
  void handle(const Frame& frame) {
    const auto* bytes = frame.payload.data();
    switch (frame.header.type) {
      case Type::Start: {
        StartConfig config;
        if (!ParseStart(frame.json(), config)) return fail("start-config");
        return start(config);
      }
      case Type::VideoFrame:
        if (frame.payload.size() <= 20) return fail("video-frame");
        return pushVideo(bytes + 20, frame.payload.size() - 20, (frame.header.flags & 1) != 0,
                         ReadLE<int64_t>(bytes), ReadLE<uint32_t>(bytes + 8),
                         ReadLE<uint32_t>(bytes + 12), ReadLE<uint32_t>(bytes + 16));
      case Type::AudioPCM:
        if (frame.payload.size() != 8 + kAudio10msBytes &&
            frame.payload.size() != 8 + 2 * kAudio10msBytes) return fail("audio-frame");
        return pushAudio(bytes + 8, frame.payload.size() - 8, ReadLE<int64_t>(bytes));
      case Type::RenewToken: {
        JsonObject json;
        if (!json.parse(frame.json())) return fail("renew-token-config");
        const auto* token = json.string("token");
        if (!token || !ValidToken(*token)) return fail("renew-token-config");
        if (active()) {
          const int code = backend_.renewToken(*token);
          if (code) onError("renew-token", code);
        }
        return;
      }
      case Type::SetPublishState: {
        JsonObject json;
        bool paused = false, published = false;
        if (!json.parse(frame.json()) || !json.boolean("paused", paused) ||
            !json.boolean("published", published)) return fail("publish-state-config");
        return setPublishState(paused, published);
      }
      case Type::Stop:
        if (!frame.payload.empty()) return fail("stop-frame");
        return stop();
      default:
        return fail("frame-type");
    }
  }

  void onJoinChannelSuccess(int64_t nowMs) {
    std::lock_guard lock(mutex_);
    if (inactive() || joined_) return;
    joined_ = true;
    statsAt_ = nowMs;
    resetKeyframe();
    state("joined", 0, 0, "join");
    if (connectionState_ == 3) state("connected", connectionReason_, 0, "connection");
  }

  void onConnectionStateChanged(int connection, int reason) {
    std::lock_guard lock(mutex_);
    if (inactive()) return;
    const bool changed = connectionState_ != connection;
    connectionState_ = connection;
    connectionReason_ = reason;
    if (!changed) return;
    if (connection == 3 && joined_) state("connected", reason, 0, "connection");
    if (connection == 4) state("reconnecting", reason, 0, "connection");
    if (connection == 5 || (connection == 1 && joined_)) failLocked("connection", 0, reason);
  }

  void onUplinkNetworkInfoUpdated(uint32_t bps, int64_t nowMs) {
    std::lock_guard lock(mutex_);
    if (inactive()) return;
    targetBps_ = bps;
    const uint64_t previous = lastTargetBps_;
    const uint64_t change = previous > bps ? previous - bps : bps - previous;
    if (targetAt_ && nowMs - *targetAt_ < 150 &&
        (change == 0 || (change * 100 < previous * 5 &&
                         (bps >= previous || change * 100 < previous * 2)))) return;
    targetAt_ = nowMs;
    lastTargetBps_ = bps;
    JsonWriter json;
    json.add("targetBitrateBps", bps);
    send(Type::UplinkTarget, json.finish());
  }

  void onIntraRequestReceived(int64_t nowMs) {
    std::lock_guard lock(mutex_);
    if (inactive()) return;
    ++intraRequests_;
    if (!joined_ || paused_ || !published_) return;
    if (!intraAt_ || nowMs - *intraAt_ >= 1000) forwardIntra(nowMs);
    else intraPending_ = true;
  }

  void onTokenPrivilegeWillExpire() {
    std::lock_guard lock(mutex_);
    if (!inactive()) send(Type::TokenWillExpire, "{}");
  }

  void onRequestToken() { fail("token-expired", 0); }
  void onEncryptionError(int code) { fail("encryption", code); }

  void onError(std::string_view stage, int code) {
    std::lock_guard lock(mutex_);
    if (inactive()) return;
    JsonWriter json;
    json.add("stage", stage);
    json.add("code", code);
    send(Type::Error, json.finish());
  }

  void onRtcStats(RtcSnapshot stats) {
    std::lock_guard lock(mutex_);
    if (!inactive()) rtc_ = stats;
  }

  // Debug evidence for the App log: an event name and numbers only.
  void onDiagnostic(std::string_view event, std::initializer_list<DiagnosticField> fields) {
    std::lock_guard lock(mutex_);
    if (!inactive()) diagnostic(event, fields);
  }

  void tick(int64_t nowMs) {
    std::lock_guard lock(mutex_);
    if (inactive() || !joined_) return;
    if (intraPending_ && nowMs - *intraAt_ >= 1000) forwardIntra(nowMs);
    const int64_t windowMs = nowMs - statsAt_;
    if (windowMs < 2000) return;

    JsonWriter json;
    json.add("windowMs", windowMs);
    json.add("pushedVideoFrames", counts_.videoFrames);
    json.add("pushedVideoBytes", counts_.videoBytes);
    json.add("pushedVideoKbps", 8.0 * static_cast<double>(counts_.videoBytes) / static_cast<double>(windowMs));
    json.add("pushedFps", 1000.0 * static_cast<double>(counts_.videoFrames) / static_cast<double>(windowMs));
    json.add("pushVideoFailures", counts_.videoFailures);
    json.add("skippedDeltaFrames", counts_.skippedDeltas);
    json.add("pushedAudioFrames", counts_.audioFrames);
    json.add("pushAudioFailures", counts_.audioFailures);
    json.add("txVideoKBitRate", rtc_.txVideoKBitRate);
    json.add("txAudioKBitRate", rtc_.txAudioKBitRate);
    json.add("txPacketLossRate", rtc_.txPacketLossRate);
    json.add("lastmileDelay", rtc_.lastmileDelay);
    json.add("gatewayRtt", rtc_.gatewayRtt);
    json.add("targetBitrateBps", targetBps_);
    json.add("intraRequests", intraRequests_ - windowIntraStart_);
    json.add("intraForwarded", counts_.intraForwarded);
    json.add("published", published_);
    json.add("paused", paused_);
    json.add("width", width_);
    json.add("height", height_);
    send(Type::Stats, json.finish());
    statsAt_ = nowMs;
    counts_ = {};
    windowIntraStart_ = intraRequests_;
  }

  void stop() {
    {
      std::lock_guard lock(mutex_);
      if (stopping_) return;
      stopping_ = true;
    }
    backend_.leaveAndRelease();
    std::lock_guard lock(mutex_);
    state("stopped", 0, 0, "stop");
  }

  bool failed() {
    std::lock_guard lock(mutex_);
    return failed_;
  }

  void fail(std::string_view stage, int code = -1) {
    std::lock_guard lock(mutex_);
    failLocked(stage, code, 0);
  }

 private:
  void start(const StartConfig& config) {
    {
      std::lock_guard lock(mutex_);
      if (started_ || inactive()) return failLocked("duplicate-start", -1, 0);
      started_ = true;
      width_ = config.width;
      height_ = config.height;
      audio_ = config.audio;
      paused_ = config.paused;
      published_ = true;
    }
    const auto result = backend_.initializeAndJoin(config);
    if (result.code) fail(result.stage, result.code);
  }

  void pushVideo(const uint8_t* data, size_t size, bool key, int64_t timestamp,
                 uint32_t width, uint32_t height, uint32_t fps) {
    {
      std::lock_guard lock(mutex_);
      if (!mediaActive()) return;
      if (awaitingKeyframe_ && !key) {
        ++counts_.skippedDeltas;
        return;
      }
    }
    const auto pushedAt = std::chrono::steady_clock::now();
    const int code = backend_.pushVideo(data, size, key, timestamp, width, height, fps);
    const int64_t durationUs = std::chrono::duration_cast<std::chrono::microseconds>(
        std::chrono::steady_clock::now() - pushedAt).count();
    std::lock_guard lock(mutex_);
    if (!firstPushReported_ && !inactive()) {
      firstPushReported_ = true;
      diagnostic("first-video-push",
                 {{"bytes", static_cast<int64_t>(size)}, {"keyFrame", key ? 1 : 0}, {"code", code},
                  {"durationUs", durationUs}, {"width", width}, {"height", height}, {"fps", fps}},
                 AnnexBNalTypes(data, size));
    }
    if (code) {
      ++counts_.videoFailures;
    } else {
      if (key) awaitingKeyframe_ = false;
      ++counts_.videoFrames;
      counts_.videoBytes += size;
      width_ = width;
      height_ = height;
    }
  }

  void pushAudio(const uint8_t* data, size_t size, int64_t timestamp) {
    if (size > kAudio10msBytes && timestamp > std::numeric_limits<int64_t>::max() - 10) {
      return fail("audio-timestamp");
    }
    for (size_t offset = 0; offset < size; offset += kAudio10msBytes) {
      {
        std::lock_guard lock(mutex_);
        if (!mediaActive() || !audio_) return;
      }
      const int code = backend_.pushAudio10ms(data + offset, kAudio10msBytes,
                                               timestamp + (offset == 0 ? 0 : 10));
      std::lock_guard lock(mutex_);
      if (code) ++counts_.audioFailures;
      else ++counts_.audioFrames;
    }
  }

  void setPublishState(bool paused, bool published) {
    bool update;
    {
      std::lock_guard lock(mutex_);
      if (inactive() || !started_) return;
      update = published_ != published;
    }
    if (update) {
      const int code = backend_.setPublished(published, published && audio_);
      if (code) return fail("publish-state", code);
    }
    std::lock_guard lock(mutex_);
    if ((!paused && paused_) || (published && !published_)) resetKeyframe();
    if (paused || !published) intraPending_ = false;
    paused_ = paused;
    published_ = published;
  }

  bool inactive() const { return stopping_ || failed_; }
  bool mediaActive() const { return joined_ && published_ && !paused_ && !inactive(); }

  bool active() {
    std::lock_guard lock(mutex_);
    return started_ && !inactive();
  }

  void resetKeyframe() {
    awaitingKeyframe_ = true;
    intraAt_.reset();
    intraPending_ = false;
  }

  void forwardIntra(int64_t nowMs) {
    intraAt_ = nowMs;
    intraPending_ = false;
    ++counts_.intraForwarded;
    JsonWriter json;
    json.add("rawCount", intraRequests_);
    send(Type::IntraRequest, json.finish());
  }

  void failLocked(std::string_view stage, int code, int reason) {
    if (inactive()) return;
    failed_ = true;
    state("failed", reason, code, stage);
  }

  void state(std::string_view value, int reason, int code, std::string_view stage) {
    JsonWriter json;
    json.add("state", value);
    json.add("reason", reason);
    json.add("errorCode", code);
    json.add("stage", stage);
    send(Type::State, json.finish());
  }

  void diagnostic(std::string_view event, std::initializer_list<DiagnosticField> fields,
                  std::string_view nalTypes = {}) {
    JsonWriter json;
    json.add("event", event);
    for (const auto& [name, value] : fields) json.add(name, value);
    if (!nalTypes.empty()) json.add("nalTypes", nalTypes);
    send(Type::Diagnostic, json.finish());
  }

  void send(Type type, std::string_view json) { emit_(type, json, output_); }

  AgoraBackend& backend_;
  Emit emit_;
  void* output_;
  std::mutex mutex_;
  bool started_ = false, joined_ = false, failed_ = false, stopping_ = false;
  bool audio_ = false, paused_ = false, published_ = false, awaitingKeyframe_ = true;
  bool firstPushReported_ = false;
  int connectionState_ = 0, connectionReason_ = 0;
  uint32_t width_ = 0, height_ = 0, targetBps_ = 0, lastTargetBps_ = 0;
  int64_t statsAt_ = 0;
  std::optional<int64_t> targetAt_, intraAt_;
  bool intraPending_ = false;
  uint64_t intraRequests_ = 0, windowIntraStart_ = 0;
  RtcSnapshot rtc_;
  struct Counts {
    uint64_t videoFrames = 0, videoBytes = 0, videoFailures = 0, skippedDeltas = 0;
    uint64_t audioFrames = 0, audioFailures = 0, intraForwarded = 0;
  } counts_;
};

}  // namespace piik::agora_publish
