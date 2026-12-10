// ADR-P0005 probe: pushes a prerecorded Annex B H.264 stream to an Agora
// channel through Native SDK 4.7.0's external encoded video source.
// The private note research/agora-native-encoded-push.zh-CN.md owns the build and
// run procedure, the measured results and the SDK pitfalls. build.ps1 places the
// executable in build/agora-native-spike/bin; that work directory holds logs.
#define WIN32_LEAN_AND_MEAN
#define NOMINMAX
#include <windows.h>
#include <wincrypt.h>
#include <winrt/Windows.Data.Json.h>

#include <IAgoraMediaEngine.h>
#include <IAgoraRtcEngine.h>

#include <algorithm>
#include <atomic>
#include <chrono>
#include <cmath>
#include <cstdlib>
#include <cstdio>
#include <filesystem>
#include <fstream>
#include <iomanip>
#include <iostream>
#include <limits>
#include <mutex>
#include <optional>
#include <stdexcept>
#include <string_view>
#include <thread>
#include <vector>

namespace fs = std::filesystem;
using namespace agora::rtc;
using Clock = std::chrono::steady_clock;
using WallClock = std::chrono::system_clock;
using namespace std::chrono_literals;

static uint32_t positive(std::wstring_view input, const char* description,
                         uint32_t limit = 0xffffffff) {
  uint32_t number = 0;
  for (wchar_t c : input) {
    if (c < L'0' || c > L'9' || number > limit / 10 ||
        (number == limit / 10 && uint32_t(c - L'0') > limit % 10)) {
      throw std::runtime_error(description);
    }
    number = number * 10 + uint32_t(c - L'0');
  }
  if (!number) throw std::runtime_error(description);
  return number;
}

struct Options {
  fs::path file, log, tokens;
  int fps = 60, width = 1920, height = 1080;
  int durationSec = 30;
  std::optional<int> targetKbps;
  TCcMode cc = CC_ENABLED;
  bool custom = false, dryRun = false;
};

static Options parseOptions(int argc, wchar_t** argv) {
  Options options;
  for (int i = 1; i < argc; ++i) {
    const std::wstring_view flag = argv[i];
    if (flag == L"--dry-run") {
      options.dryRun = true;
      continue;
    }
    if (++i == argc) throw std::runtime_error("Missing option value.");
    const std::wstring_view value = argv[i];
    const auto number = [&] {
      return int(positive(value, "Numeric options require a positive integer.", INT_MAX));
    };
    if (flag == L"--file") options.file = value;
    else if (flag == L"--log") options.log = value;
    else if (flag == L"--tokens") options.tokens = value;
    else if (flag == L"--fps") options.fps = number();
    else if (flag == L"--width") options.width = number();
    else if (flag == L"--height") options.height = number();
    else if (flag == L"--duration-sec") options.durationSec = number();
    else if (flag == L"--target-kbps") options.targetKbps = number();
    else if (flag == L"--cc" && value == L"enabled") options.cc = CC_ENABLED;
    else if (flag == L"--cc" && value == L"disabled") options.cc = CC_DISABLED;
    else if (flag == L"--track" && value == L"default") options.custom = false;
    else if (flag == L"--track" && value == L"custom") options.custom = true;
    else throw std::runtime_error("Invalid option or option value.");
  }
  if (options.file.empty() || (!options.dryRun && options.log.empty())) {
    throw std::runtime_error("--file is required, and live mode requires --log.");
  }
  return options;
}

static std::vector<unsigned char> readFile(const fs::path& path) {
  std::ifstream input(path, std::ios::binary | std::ios::ate);
  if (!input) throw std::runtime_error("Could not open input file.");
  const auto size = input.tellg();
  if (size < 0) throw std::runtime_error("Could not determine input size.");
  std::vector<unsigned char> bytes(static_cast<size_t>(size));
  input.seekg(0);
  if (!input.read(reinterpret_cast<char*>(bytes.data()), size)) {
    throw std::runtime_error("Could not read input file.");
  }
  return bytes;
}

struct AccessUnit {
  size_t offset = 0, size = 0;
  bool idr = false, sps = false, pps = false, vcl = false;
};

struct AnnexB {
  std::vector<unsigned char> bytes;
  std::vector<AccessUnit> units;
  std::vector<size_t> idrs;
  int profile = -1, level = -1;
  size_t fillerBytes = 0;

  explicit AnnexB(const fs::path& path) : bytes(readFile(path)) {
    struct Start { size_t offset, header; };
    const auto startAt = [&](size_t from) -> Start {
      for (size_t i = from; i + 2 < bytes.size(); ++i) {
        if (bytes[i] == 0 && bytes[i + 1] == 0 && bytes[i + 2] == 1) {
          return {i > from && bytes[i - 1] == 0 ? i - 1 : i, i + 3};
        }
      }
      return {bytes.size(), bytes.size()};
    };
    AccessUnit unit{};
    bool sawAud = false;
    const auto finish = [&](size_t end) {
      if (!unit.vcl) throw std::runtime_error("An AUD-delimited access unit has no video slice.");
      unit.size = end - unit.offset;
      if (unit.idr) idrs.push_back(units.size());
      units.push_back(unit);
    };
    for (auto nal = startAt(0); nal.header < bytes.size();) {
      const auto next = startAt(nal.header + 1);
      const int type = bytes[nal.header] & 31;
      if (type == 9) {
        if (sawAud || unit.vcl) {
          finish(nal.offset);
          unit = {};
          unit.offset = nal.offset;
        }
        // Retain any SPS/PPS before the first AUD with the first access unit.
        sawAud = true;
      } else if (type == 7) {
        unit.sps = true;
        if (profile < 0 && nal.header + 3 < next.offset) {
          profile = bytes[nal.header + 1];
          level = bytes[nal.header + 3];
        }
      } else if (type == 8) {
        unit.pps = true;
      } else if (type == 12) {
        fillerBytes += next.offset - nal.offset;
      } else if (type >= 1 && type <= 5) {
        unit.vcl = true;
        unit.idr |= type == 5;
      }
      nal = next;
    }
    if (!sawAud) throw std::runtime_error("No Annex B AUD (NAL type 9) found.");
    finish(bytes.size());
  }

  void describe(int fps) const {
    size_t maxSize = 0, idrsWithParameters = 0;
    for (const auto& unit : units) {
      maxSize = std::max(maxSize, unit.size);
      if (unit.idr && unit.sps && unit.pps) ++idrsWithParameters;
    }
    const double duration = double(units.size()) / fps;
    std::cout << "AUs: " << units.size() << "\nIDRs: " << idrs.size()
              << " (with SPS/PPS: " << idrsWithParameters << ")\nIDR AU positions (0-based):";
    for (size_t index : idrs) std::cout << ' ' << index;
    std::cout << std::fixed << std::setprecision(2)
              << "\nAU bytes average/max: " << double(bytes.size()) / units.size() << '/' << maxSize
              << "\nImplied kbps at " << fps << " fps: " << double(bytes.size()) * 0.008 / duration
              << "\nNon-filler kbps: " << double(bytes.size() - fillerBytes) * 0.008 / duration
              << "\nSPS profile_idc/level_idc: " << profile << '/' << level << '\n';
  }
};

static std::wstring environment(const wchar_t* name) {
  const auto length = GetEnvironmentVariableW(name, nullptr, 0);
  if (!length) return {};
  std::wstring value(length, L'\0');
  const auto copied = GetEnvironmentVariableW(name, value.data(), length);
  if (copied >= length) throw std::runtime_error("Credential environment changed while reading it.");
  value.resize(copied);
  return value;
}

struct Credentials {
  std::string appId, token, channel, key, salt;
  agora::rtc::uid_t uid = 0;
};

static Credentials readCredentials(const fs::path& tokens) {
  Credentials config;
  if (tokens.empty()) {
    config.appId = winrt::to_string(environment(L"AGORA_APP_ID"));
    config.token = winrt::to_string(environment(L"AGORA_TOKEN"));
    config.channel = winrt::to_string(environment(L"AGORA_CHANNEL"));
    config.uid = positive(environment(L"AGORA_UID"), "AGORA_UID must be a nonzero uint32.");
    config.key = winrt::to_string(environment(L"AGORA_ENC_SECRET"));
    config.salt = winrt::to_string(environment(L"AGORA_ENC_SALT_B64"));
  } else {
    winrt::init_apartment();
    try {
      const auto bytes = readFile(tokens);
      const std::string_view json(reinterpret_cast<const char*>(bytes.data()), bytes.size());
      const auto object = winrt::Windows::Data::Json::JsonObject::Parse(winrt::to_hstring(json));
      config.appId = winrt::to_string(object.GetNamedString(L"appId"));
      config.token = winrt::to_string(object.GetNamedString(L"publisherToken"));
      config.channel = winrt::to_string(object.GetNamedString(L"channel"));
      const auto uid = object.GetNamedNumber(L"publisherUid");
      if (!std::isfinite(uid) || uid < 1 || uid > 0xffffffff || uid != std::floor(uid)) {
        throw std::runtime_error("publisherUid must be a nonzero uint32.");
      }
      config.uid = static_cast<agora::rtc::uid_t>(uid);
      config.key = winrt::to_string(object.GetNamedString(L"encSecret", L""));
      config.salt = winrt::to_string(object.GetNamedString(L"encSaltB64", L""));
    } catch (const winrt::hresult_error&) {
      winrt::uninit_apartment();
      throw std::runtime_error("Invalid publisher tokens JSON or missing required fields.");
    } catch (...) {
      winrt::uninit_apartment();
      throw;
    }
    winrt::uninit_apartment();
  }
  for (const auto* field : {&config.appId, &config.token, &config.channel, &config.key, &config.salt}) {
    if (field->find('\0') != std::string::npos) throw std::runtime_error("Invalid credential field.");
  }
  if (config.appId.empty() || config.token.empty() || config.channel.empty()) {
    throw std::runtime_error("Provide App ID, publisher token and channel.");
  }
  if (config.key.empty() != config.salt.empty()) {
    throw std::runtime_error("Provide both encryption secret and salt, or omit both.");
  }
  return config;
}

class EventLog {
  struct Field {
    const char* key;
    double value;

    template <class Number>
    Field(const char* key, Number value) : key(key), value(static_cast<double>(value)) {}
  };

  std::ofstream file_;
  std::mutex mutex_;

 public:
  explicit EventLog(const fs::path& path) : file_(path, std::ios::app) {
    if (!file_) throw std::runtime_error("Could not open the JSONL event log.");
    file_ << std::setprecision(15);
  }

  void event(const char* name, std::initializer_list<Field> fields = {}) {
    std::scoped_lock lock(mutex_);
    const auto now = WallClock::now();
    const auto seconds = std::chrono::time_point_cast<std::chrono::seconds>(now);
    const time_t epoch = WallClock::to_time_t(seconds);
    std::tm utc{};
    gmtime_s(&utc, &epoch);
    const auto ms = std::chrono::duration_cast<std::chrono::milliseconds>(now - seconds).count();
    char stamp[32];
    std::strftime(stamp, sizeof(stamp), "%Y-%m-%dT%H:%M:%S", &utc);
    file_ << "{\"t\":\"" << stamp << '.' << std::setw(3) << std::setfill('0') << ms
          << "Z\",\"event\":\"" << name << '"';
    std::cout << name;
    size_t column = 0;
    for (auto [key, value] : fields) {
      file_ << ",\"" << key << "\":";
      if (std::isfinite(value)) file_ << value;
      else file_ << "null";
      if (column++ < 6) std::cout << ' ' << key << '=' << value;
    }
    file_ << "}\n" << std::flush;
    std::cout << '\n' << std::flush;
  }

  void check(const char* api, int rc) {
    event(api, {{"rc", rc}});
    if (rc != 0) throw std::runtime_error("SDK setup failed. See API return codes above.");
  }
};

struct IntraRequest {
  Clock::time_point firstAt;
  size_t count = 0, framesSkipped = 0;
};

class Events : public IRtcEngineEventHandler {
  EventLog& log_;
  std::mutex intraMutex_;
  std::optional<IntraRequest> pending_;

 public:
  std::atomic<bool> joined{false}, failed{false};
  std::atomic<int> uplinkBps{-1};
  std::atomic<unsigned> intraCount{0};

  explicit Events(EventLog& log) : log_(log) {}

  void onJoinChannelSuccess(const char*, agora::rtc::uid_t uid, int elapsed) override {
    log_.event("onJoinChannelSuccess", {{"uid", uid}, {"elapsedMs", elapsed}});
    joined = true;
  }
  void onConnectionStateChanged(CONNECTION_STATE_TYPE state,
                                CONNECTION_CHANGED_REASON_TYPE reason) override {
    log_.event("onConnectionStateChanged", {{"state", state}, {"reason", reason}});
    if (state == CONNECTION_STATE_FAILED) failed = true;
  }
  void onError(int code, const char*) override { log_.event("onError", {{"code", code}}); }
  void onUserJoined(agora::rtc::uid_t uid, int elapsed) override {
    log_.event("onUserJoined", {{"uid", uid}, {"elapsedMs", elapsed}});
  }
  void onUserOffline(agora::rtc::uid_t uid, USER_OFFLINE_REASON_TYPE reason) override {
    log_.event("onUserOffline", {{"uid", uid}, {"reason", reason}});
  }
  void onEncryptionError(ENCRYPTION_ERROR_TYPE type) override {
    log_.event("onEncryptionError", {{"type", type}});
  }
  void onNetworkQuality(agora::rtc::uid_t uid, int tx, int rx) override {
    if (uid == 0) log_.event("onNetworkQuality", {{"uid", uid}, {"txQuality", tx}, {"rxQuality", rx}});
  }
  void onIntraRequestReceived() override {
    const auto now = Clock::now();
    std::scoped_lock lock(intraMutex_);
    if (!pending_) pending_ = IntraRequest{now};
    ++pending_->count;
    log_.event("onIntraRequestReceived", {{"total", ++intraCount}});
  }
  std::optional<IntraRequest> takeIntraRequest() {
    std::scoped_lock lock(intraMutex_);
    auto request = pending_;
    pending_.reset();
    return request;
  }
  void onUplinkNetworkInfoUpdated(const UplinkNetworkInfo& info) override {
    uplinkBps = info.video_encoder_target_bitrate_bps;
    log_.event("onUplinkNetworkInfoUpdated",
               {{"video_encoder_target_bitrate_bps", info.video_encoder_target_bitrate_bps}});
  }
  void onLocalVideoStats(VIDEO_SOURCE_TYPE source, const LocalVideoStats& s) override {
    log_.event("onLocalVideoStats", {
      {"sentBitrate", s.sentBitrate}, {"sentFrameRate", s.sentFrameRate},
      {"encoderOutputFrameRate", s.encoderOutputFrameRate}, {"targetBitrate", s.targetBitrate},
      {"encodedBitrate", s.encodedBitrate}, {"txPacketLossRate", s.txPacketLossRate},
      {"codecType", s.codecType}, {"source", source}, {"uid", s.uid},
      {"encodedFrameWidth", s.encodedFrameWidth}, {"encodedFrameHeight", s.encodedFrameHeight},
      {"encodedFrameCount", s.encodedFrameCount}, {"targetFrameRate", s.targetFrameRate},
      {"captureFrameRate", s.captureFrameRate}, {"qualityAdaptIndication", s.qualityAdaptIndication},
      {"dualStreamEnabled", s.dualStreamEnabled}, {"hwEncoderAccelerating", s.hwEncoderAccelerating},
    });
  }
  void onRtcStats(const RtcStats& s) override {
    log_.event("onRtcStats", {
      {"txKBitRate", s.txKBitRate}, {"txVideoKBitRate", s.txVideoKBitRate},
      {"gatewayRtt", s.gatewayRtt}, {"lastmileDelay", s.lastmileDelay},
      {"txPacketLossRate", s.txPacketLossRate}, {"txVideoBytes", s.txVideoBytes},
      {"txBytes", s.txBytes}, {"duration", s.duration}, {"userCount", s.userCount},
      {"connectTimeMs", s.connectTimeMs}, {"rxPacketLossRate", s.rxPacketLossRate},
    });
  }
};

struct Session {
  EventLog& log;
  IRtcEngine* engine;
  agora::media::IMediaEngine* media = nullptr;
  video_track_id_t track = 0;
  bool joinRequested = false;

  ~Session() {
    if (!engine) return;
    if (joinRequested) log.event("leaveChannel", {{"rc", engine->leaveChannel()}});
    if (track) log.event("destroyCustomEncodedVideoTrack", {{"rc", engine->destroyCustomEncodedVideoTrack(track)}});
    if (media) {
      media->release();
      log.event("IMediaEngine.release");
    }
    IRtcEngine::release();
    log.event("IRtcEngine.release");
  }
};

static std::atomic<bool> interrupted{false};

static BOOL WINAPI handleControl(DWORD event) {
  if (event != CTRL_C_EVENT && event != CTRL_BREAK_EVENT) return FALSE;
  interrupted = true;
  return TRUE;
}

static void push(const Options& options, const AnnexB& stream, Session& session, Events& events) {
  using Seconds = std::chrono::duration<double>;
  EncodedVideoFrameInfo info;
  info.codecType = VIDEO_CODEC_H264;
  info.width = options.width;
  info.height = options.height;
  info.framesPerSecond = options.fps;
  info.rotation = VIDEO_ORIENTATION_0;

  const size_t firstIdr = stream.idrs.front();
  const auto start = Clock::now();
  auto windowStart = start;
  size_t index = firstIdr, frames = 0, bytes = 0, windowFailures = 0, failures = 0;
  std::optional<IntraRequest> awaitingIdr;
  const auto summary = [&](Clock::time_point now) {
    const double elapsed = Seconds(now - windowStart).count();
    session.log.event("pushSummary", {
      {"pushedFps", frames / elapsed}, {"pushedKbps", bytes * 0.008 / elapsed},
      {"pushFailures", double(windowFailures)}, {"pushFailuresTotal", double(failures)},
      {"uplinkTargetBps", events.uplinkBps.load()}, {"intraRequests", events.intraCount.load()},
    });
    frames = bytes = windowFailures = 0;
    windowStart = now;
  };
  const uint64_t ticks = uint64_t(options.durationSec) * options.fps;
  for (uint64_t tick = 0; tick < ticks; ++tick) {
    const auto due = start + std::chrono::duration_cast<Clock::duration>(Seconds(double(tick) / options.fps));
    std::this_thread::sleep_until(due);
    if (interrupted || events.failed || Clock::now() >= start + std::chrono::seconds(options.durationSec)) break;
    if (auto request = events.takeIntraRequest()) {
      if (awaitingIdr) {
        awaitingIdr->count += request->count;
      } else {
        const auto next = std::lower_bound(stream.idrs.begin(), stream.idrs.end(), index);
        // The playback loop starts at its first IDR, so there are no leading deltas after wrap.
        request->framesSkipped = next == stream.idrs.end() ? stream.units.size() - index : *next - index;
        index = next == stream.idrs.end() ? firstIdr : *next;
        awaitingIdr = request;
      }
    }

    const auto& unit = stream.units[index];
    info.frameType = unit.idr ? VIDEO_FRAME_TYPE_KEY_FRAME : VIDEO_FRAME_TYPE_DELTA_FRAME;
    info.captureTimeMs = std::chrono::duration_cast<std::chrono::milliseconds>(
        WallClock::now().time_since_epoch()).count();
    const int rc = session.media->pushEncodedVideoImage(
        stream.bytes.data() + unit.offset, unit.size, info, session.track);
    if (rc == 0) {
      ++frames;
      bytes += unit.size;
      if (awaitingIdr) {
        session.log.event("intraIdrPushed", {
          {"auIndex", double(index)}, {"framesSkipped", double(awaitingIdr->framesSkipped)},
          {"latencyMs", 1000 * Seconds(Clock::now() - awaitingIdr->firstAt).count()},
          {"requests", double(awaitingIdr->count)},
        });
        awaitingIdr.reset();
      }
    } else {
      ++windowFailures;
      if (++failures <= 5) {
        session.log.event("pushEncodedVideoImage", {{"rc", rc}, {"auIndex", double(index)}});
      }
    }
    if (!awaitingIdr && ++index == stream.units.size()) index = firstIdr;
    const auto now = Clock::now();
    if (now - windowStart >= 2s) summary(now);
  }
  if (frames || windowFailures) summary(Clock::now());
}

static fs::path spikeRoot() {
  wchar_t module[32768];
  const auto size = GetModuleFileNameW(nullptr, module, static_cast<DWORD>(std::size(module)));
  if (!size || size == std::size(module)) throw std::runtime_error("Could not locate the executable.");
  return fs::canonical(fs::path(std::wstring_view(module, size)).parent_path().parent_path());
}

static fs::path outputPath(const fs::path& root, const fs::path& path) {
  const auto resolved = fs::weakly_canonical(fs::absolute(path));
  const auto relative = resolved.lexically_relative(root);
  if (relative.empty() || relative == L"." || *relative.begin() == L"..") {
    throw std::runtime_error("Log files must be inside the work directory (build/agora-native-spike).");
  }
  return resolved;
}

static void publish(const Options& options, const AnnexB& stream) {
  if (stream.idrs.empty()) throw std::runtime_error("Live mode requires at least one IDR AU.");
  const auto config = readCredentials(options.tokens);
  EncryptionConfig encryption;
  if (!config.key.empty()) {
    encryption.encryptionMode = AES_128_GCM2;
    encryption.encryptionKey = config.key.c_str();
    DWORD size = sizeof(encryption.encryptionKdfSalt);
    if (!CryptStringToBinaryA(config.salt.c_str(), 0, CRYPT_STRING_BASE64 | CRYPT_STRING_STRICT,
                             encryption.encryptionKdfSalt, &size, nullptr, nullptr) ||
        size != sizeof(encryption.encryptionKdfSalt)) {
      throw std::runtime_error("Encryption salt must decode to exactly 32 bytes.");
    }
  }

  const auto root = spikeRoot();
  const auto logPath = outputPath(root, options.log);
  const auto sdkLog = outputPath(root, root / L"logs/agorasdk.log");
  if (logPath == sdkLog) throw std::runtime_error("Choose a separate application JSONL log.");
  fs::create_directories(logPath.parent_path());
  fs::create_directories(sdkLog.parent_path());
  EventLog log(logPath);
  Events events(log);
  if (!SetConsoleCtrlHandler(handleControl, TRUE)) throw std::runtime_error("Could not register Ctrl+C.");
  if (!SetDefaultDllDirectories(LOAD_LIBRARY_SEARCH_APPLICATION_DIR | LOAD_LIBRARY_SEARCH_SYSTEM32)) {
    throw std::runtime_error("Could not configure SDK DLL search.");
  }
  Session session{log, createAgoraRtcEngine()};
  log.event("createAgoraRtcEngine", {{"ok", session.engine != nullptr}});
  if (!session.engine) throw std::runtime_error("Could not create the Agora engine.");

  const auto sdkLogUtf8 = sdkLog.u8string();
  RtcEngineContext context;
  context.appId = config.appId.c_str();
  context.eventHandler = &events;
  context.channelProfile = agora::CHANNEL_PROFILE_LIVE_BROADCASTING;
  context.logConfig.filePath = sdkLogUtf8.c_str();
  context.logConfig.level = agora::commons::LOG_LEVEL::LOG_LEVEL_NONE;
  context.autoRegisterAgoraExtensions = false;
  log.check("initialize", session.engine->initialize(context));
  log.check("enableVideo", session.engine->enableVideo());

  void* media = nullptr;
  log.check("queryInterface.mediaEngine", session.engine->queryInterface(AGORA_IID_MEDIA_ENGINE, &media));
  session.media = static_cast<agora::media::IMediaEngine*>(media);
  if (!session.media) throw std::runtime_error("SDK returned a null media engine.");

  SenderOptions sender;
  sender.codecType = VIDEO_CODEC_H264;
  sender.ccMode = options.cc;
  if (options.targetKbps) sender.targetBitrate = *options.targetKbps;
  log.event("senderOptions", {{"codecType", sender.codecType}, {"ccMode", sender.ccMode},
                             {"targetKbps", sender.targetBitrate}, {"customTrack", options.custom}});
  ChannelMediaOptions channel;
  channel.channelProfile = agora::CHANNEL_PROFILE_LIVE_BROADCASTING;
  channel.clientRoleType = CLIENT_ROLE_BROADCASTER;
  channel.publishCameraTrack = false;
  channel.publishMicrophoneTrack = false;
  channel.publishScreenTrack = false;
  channel.publishCustomVideoTrack = false;
  channel.publishEncodedVideoTrack = true;
  channel.autoSubscribeAudio = false;
  channel.autoSubscribeVideo = false;
  channel.enableAudioRecordingOrPlayout = false;
  if (options.custom) {
    const auto id = session.engine->createCustomEncodedVideoTrack(sender);
    log.event("createCustomEncodedVideoTrack", {{"trackId", id}});
    if (id == 0 || id > static_cast<video_track_id_t>(INT_MAX)) {
      throw std::runtime_error("Could not create the custom encoded track.");
    }
    session.track = id;
    channel.customVideoTrackId = id;
  } else {
    log.check("setExternalVideoSource",
              session.media->setExternalVideoSource(true, false, agora::media::ENCODED_VIDEO_FRAME, sender));
  }
  if (!config.key.empty()) log.check("enableEncryption", session.engine->enableEncryption(true, encryption));
  if (interrupted) return;
  log.check("joinChannel", session.engine->joinChannel(config.token.c_str(), config.channel.c_str(), config.uid, channel));
  session.joinRequested = true;

  const auto deadline = Clock::now() + 30s;
  while (!events.joined && !events.failed && !interrupted && Clock::now() < deadline) {
    std::this_thread::sleep_for(20ms);
  }
  if (interrupted) return;
  if (!events.joined || events.failed) throw std::runtime_error("Join failed or timed out waiting for onJoinChannelSuccess.");
  std::thread worker(push, std::cref(options), std::cref(stream), std::ref(session), std::ref(events));
  worker.join();
  if (events.failed) throw std::runtime_error("SDK connection entered the failed state.");
}

int wmain(int argc, wchar_t** argv) {
  try {
    const auto options = parseOptions(argc, argv);
    const AnnexB stream(options.file);
    if (options.dryRun) stream.describe(options.fps);
    else publish(options, stream);
    return 0;
  } catch (const std::exception& error) {
    std::cerr << error.what() << '\n';
  } catch (const winrt::hresult_error&) {
    std::cerr << "Windows credential loading failed.\n";
  }
  return 1;
}
