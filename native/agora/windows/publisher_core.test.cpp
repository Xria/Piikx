#include "publisher_core.h"

#include <cassert>
#include <utility>

using namespace piik::agora_publish;

namespace {

constexpr std::string_view kAppId = "0123456789abcdef0123456789abcdef";
constexpr std::string_view kChannel = "private-channel";
constexpr std::string_view kToken = "test-sensitive-token";
constexpr std::string_view kSecret = "0123456789abcdef0123456789abcdef0123456789abcdef";
constexpr std::string_view kSalt = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=";

std::string StartJson(std::string_view app = kAppId, std::string_view secret = kSecret,
                      std::string_view salt = kSalt, uint32_t uid = 8675309,
                      int bitrate = 60000, bool audio = true) {
  JsonWriter json;
  json.add("appId", app);
  json.add("channel", kChannel);
  json.add("uid", uid);
  json.add("token", kToken);
  json.add("encryptionSecret", secret);
  json.add("encryptionSalt", salt);
  json.add("targetBitrateKbps", bitrate);
  json.add("width", 1920);
  json.add("height", 1080);
  json.add("fps", 60);
  json.add("audio", audio);
  json.add("audioBitrate", 128000);
  json.add("paused", false);
  return std::string(json.finish());
}

struct MockBackend final : AgoraBackend {
  unsigned joins = 0, leaves = 0, video = 0;
  int videoResult = 0;
  std::vector<std::pair<int64_t, uint8_t>> audio;
  std::vector<std::pair<bool, bool>> publish;
  std::string renewed;

  BackendResult initializeAndJoin(const StartConfig& config) override {
    ++joins;
    assert(config.channel == kChannel && config.token == kToken);
    assert(config.targetBitrateKbps == 50000);
    return {};
  }
  int pushVideo(const uint8_t* data, size_t size, bool key, int64_t ts,
                uint32_t width, uint32_t height, uint32_t fps) override {
    assert(size == 125 && data[0] == (key ? 0x65 : 0x41));
    assert(ts == 42 && width == 1280 && height == 720 && fps == 60);
    ++video;
    return videoResult;
  }
  int pushAudio10ms(const uint8_t* data, size_t size, int64_t ts) override {
    assert(size == kAudio10msBytes);
    audio.emplace_back(ts, data[0]);
    return 0;
  }
  int renewToken(const std::string& token) override {
    renewed = token;
    return 0;
  }
  int setPublished(bool videoPublished, bool audioPublished) override {
    publish.emplace_back(videoPublished, audioPublished);
    return 0;
  }
  void leaveAndRelease() override { ++leaves; }
};

struct Session {
  MockBackend backend;
  std::vector<std::pair<Type, std::string>> events;
  std::vector<std::string> diagnostics;
  PublisherCore core{backend, &Session::emit, this};

  static void emit(Type type, std::string_view json, void* context) {
    for (const auto credential : {kAppId, kChannel, kToken, kSecret, kSalt,
                                  std::string_view("8675309"), std::string_view("replacement-auth")}) {
      assert(json.find(credential) == std::string_view::npos);
    }
    for (const std::string_view key : {"\"appId\"", "\"channel\"", "\"uid\"", "\"token\"",
                                       "\"encryptionSecret\"", "\"encryptionSalt\""}) {
      assert(json.find(key) == std::string_view::npos);
    }
    // Diagnostics are evidence beside the protocol events the tests count.
    auto& session = *static_cast<Session*>(context);
    if (type == Type::Diagnostic) session.diagnostics.emplace_back(json);
    else session.events.emplace_back(type, json);
  }

  void command(Type type, std::string_view json = {}) {
    const Frame frame{{type, 0, static_cast<uint32_t>(json.size())},
                      std::vector<uint8_t>(json.begin(), json.end())};
    core.handle(frame);
  }

  void join(bool audio = true) {
    command(Type::Start, StartJson(kAppId, kSecret, kSalt, 8675309, 60000, audio));
    assert(backend.joins == 1 && events.empty());
    core.onConnectionStateChanged(3, 1);
    assert(events.empty());
    core.onJoinChannelSuccess(0);
    expect(0, Type::State, R"("state":"joined")");
    expect(1, Type::State, R"("state":"connected")");
    events.clear();
  }

  void video(bool key) {
    Frame frame{{Type::VideoFrame, static_cast<uint16_t>(key), 145}, std::vector<uint8_t>(145)};
    frame.payload[0] = 42;
    frame.payload[8] = 0;
    frame.payload[9] = 5;
    frame.payload[12] = 208;
    frame.payload[13] = 2;
    frame.payload[16] = 60;
    frame.payload[20] = key ? 0x65 : 0x41;
    core.handle(frame);
  }

  void pcm(size_t chunks) {
    Frame frame{{Type::AudioPCM, 0, static_cast<uint32_t>(8 + chunks * kAudio10msBytes)},
                std::vector<uint8_t>(8 + chunks * kAudio10msBytes)};
    frame.payload[0] = 80;
    frame.payload[8] = 1;
    if (chunks == 2) frame.payload[8 + kAudio10msBytes] = 2;
    core.handle(frame);
  }

  void expect(size_t index, Type type, std::string_view fragment) const {
    assert(index < events.size() && events[index].first == type);
    assert(events[index].second.find(fragment) != std::string::npos);
  }
};

void TestProtocol() {
  const auto encoded = EncodeHeader(Type::VideoFrame, 1, 0x00654321);
  assert((encoded == HeaderBytes{1, 2, 1, 0, 0x21, 0x43, 0x65, 0}));
  Header header;
  assert(DecodeHeader(encoded, header));
  assert(header.type == Type::VideoFrame && header.flags == 1 && header.length == 0x654321);
  assert(DecodeHeader(EncodeHeader(Type::VideoFrame, 0, 8 * 1024 * 1024), header));
  assert(!DecodeHeader(EncodeHeader(Type::VideoFrame, 0, 8 * 1024 * 1024 + 1), header));
  assert(DecodeHeader(EncodeHeader(Type::Start, 0, 65536), header));
  assert(!DecodeHeader(EncodeHeader(Type::Start, 0, 65537), header));
  assert(!DecodeHeader(EncodeHeader(Type::Start, 1, 0), header));
  assert(!DecodeHeader(HeaderBytes{2, 1}, header));
  constexpr std::array<uint8_t, 8> negative{0xfe, 255, 255, 255, 255, 255, 255, 255};
  assert(ReadLE<int64_t>(negative.data()) == -2);

  FILE* file = nullptr;
#ifdef _WIN32
  assert(tmpfile_s(&file) == 0);
#else
  file = std::tmpfile();
#endif
  assert(file);
  assert(WriteFrame(file, Type::TokenWillExpire, "{}"));
  const auto truncated = EncodeHeader(Type::Start, 0, 4);
  assert(std::fwrite(truncated.data(), 1, truncated.size(), file) == truncated.size());
  assert(std::fputs("{}", file) >= 0);
  std::rewind(file);
  Frame first;
  assert(ReadFrame(file, first) == ReadResult::Frame);
  assert(first.header.type == Type::TokenWillExpire && first.json() == "{}");
  Frame second;
  assert(ReadFrame(file, second) == ReadResult::Invalid);
  assert(std::fclose(file) == 0);

  const std::string escaped = "\"\\/\b\f\n\r\t\x01 世界";
  JsonWriter writer;
  writer.add("text", escaped);
  JsonObject roundTrip;
  assert(roundTrip.parse(writer.finish()));
  assert(*roundTrip.string("text") == escaped);
  JsonObject unicode;
  constexpr std::string_view unicodeText = R"({"text":"\u0041\uD83D\uDE00\/"})";
  assert(unicode.parse(unicodeText));
  assert(*unicode.string("text") == "A\xF0\x9F\x98\x80/");
  JsonObject malformed;
  constexpr std::string_view malformedText = R"({"text":"\uD800x"})";
  assert(!malformed.parse(malformedText));
}

void TestConfig() {
  StartConfig config;
  assert(ParseStart(StartJson(), config));
  assert(config.encryptionSaltBytes.front() == 0 && config.encryptionSaltBytes.back() == 31);
  assert(!ParseStart(StartJson("x"), config));
  assert(!ParseStart(StartJson(kAppId, std::string(64, 'a')), config));
  assert(!ParseStart(StartJson(kAppId, kSecret, "AA=="), config));
  assert(!ParseStart(StartJson(kAppId, kSecret, kSalt, 0), config));
  assert(ParseStart(StartJson(kAppId, kSecret, kSalt, 20, -1), config));
  assert(config.targetBitrateKbps == 100);
}

void TestMediaAndStats() {
  Session session;
  session.join();
  session.video(false);
  assert(session.backend.video == 0);
  session.backend.videoResult = -1;
  session.video(true);
  session.video(false);
  assert(session.backend.video == 1);

  session.backend.videoResult = 0;
  session.video(true);
  session.video(false);
  assert(session.backend.video == 3);
  session.pcm(2);
  assert((session.backend.audio == std::vector<std::pair<int64_t, uint8_t>>{{80, uint8_t{1}}, {90, uint8_t{2}}}));

  session.core.onRtcStats({2500, 96, 1, 48, 42});
  session.core.tick(1999);
  assert(session.events.empty());
  session.core.tick(2000);
  for (const std::string_view fragment : {R"("windowMs":2000)", R"("pushedVideoFrames":2)",
      R"("pushedVideoBytes":250)", R"("pushedVideoKbps":1)", R"("pushedFps":1)",
      R"("skippedDeltaFrames":2)", R"("pushVideoFailures":1)", R"("pushedAudioFrames":2)",
      R"("txVideoKBitRate":2500)", R"("gatewayRtt":42)", R"("width":1280)", R"("height":720)"}) {
    session.expect(0, Type::Stats, fragment);
  }
  session.core.tick(4000);
  session.expect(1, Type::Stats, R"("pushedVideoFrames":0)");

  session.core.onIntraRequestReceived(4010);
  session.command(Type::SetPublishState, R"({"paused":true,"published":true})");
  session.video(true);
  session.pcm(1);
  assert(session.backend.video == 3 && session.backend.audio.size() == 2 && session.backend.publish.empty());
  session.command(Type::SetPublishState, R"({"paused":false,"published":true})");
  session.core.onIntraRequestReceived(4020);
  session.expect(3, Type::IntraRequest, R"("rawCount":2)");
  session.video(false);
  assert(session.backend.video == 3);

  session.command(Type::SetPublishState, R"({"paused":true,"published":true})");
  session.command(Type::SetPublishState, R"({"paused":true,"published":false})");
  session.command(Type::SetPublishState, R"({"paused":false,"published":false})");
  session.pcm(1);
  assert(session.backend.audio.size() == 2);
  session.command(Type::SetPublishState, R"({"paused":false,"published":true})");
  assert((session.backend.publish == std::vector<std::pair<bool, bool>>{{false, false}, {true, true}}));
  session.core.onIntraRequestReceived(4030);
  session.expect(4, Type::IntraRequest, R"("rawCount":3)");
  session.video(false);
  assert(session.backend.video == 3);
  session.video(true);
  session.pcm(1);
  assert(session.backend.video == 4 && session.backend.audio.size() == 3);

  Session silent;
  silent.join(false);
  silent.pcm(1);
  assert(silent.backend.audio.empty());
}

void TestCallbacks() {
  Session session;
  session.join();
  auto& core = session.core;
  core.onIntraRequestReceived(10);
  core.onIntraRequestReceived(20);
  core.onIntraRequestReceived(30);
  core.tick(1009);
  assert(session.events.size() == 1);
  core.tick(1010);
  core.tick(1011);
  assert(session.events.size() == 2);
  session.expect(0, Type::IntraRequest, R"("rawCount":1)");
  session.expect(1, Type::IntraRequest, R"("rawCount":3)");

  core.onUplinkNetworkInfoUpdated(1000000, 1020);
  core.onUplinkNetworkInfoUpdated(980000, 1030);
  core.onUplinkNetworkInfoUpdated(980001, 1179);
  assert(session.events.size() == 4);
  core.onUplinkNetworkInfoUpdated(980001, 1180);
  core.onUplinkNetworkInfoUpdated(1030000, 1181);
  assert(session.events.size() == 6);
  session.expect(2, Type::UplinkTarget, R"("targetBitrateBps":1000000)");
  session.expect(3, Type::UplinkTarget, R"("targetBitrateBps":980000)");
  session.expect(4, Type::UplinkTarget, R"("targetBitrateBps":980001)");
  session.expect(5, Type::UplinkTarget, R"("targetBitrateBps":1030000)");

  core.onTokenPrivilegeWillExpire();
  session.expect(6, Type::TokenWillExpire, "{}");
  assert(session.events[6].second == "{}");
  session.command(Type::RenewToken, R"({"token":"replacement-auth"})");
  assert(session.backend.renewed == "replacement-auth");
  assert(session.events.size() == 7);

  core.onConnectionStateChanged(4, 2);
  core.onConnectionStateChanged(3, 3);
  session.expect(7, Type::State, R"("state":"reconnecting")");
  session.expect(8, Type::State, R"("state":"connected")");
  core.stop();
  core.stop();
  core.onConnectionStateChanged(1, 5);
  session.expect(9, Type::State, R"("state":"stopped")");
  assert(session.backend.leaves == 1 && session.events.size() == 10 && !core.failed());
}

void TestDiagnostics() {
  constexpr uint8_t aud[] = {0, 0, 0, 1, 0x09, 0xf0, 0, 0, 0, 1, 0x67, 0x64, 0, 0, 1, 0x68, 0xee,
                             0, 0, 1, 0x06, 0x05, 0, 0, 0, 1, 0x65, 0x88};
  assert(AnnexBNalTypes(aud, sizeof aud) == "9,7,8,6,5");
  assert(AnnexBNalTypes(aud, sizeof aud, 2) == "9,7");
  constexpr uint8_t raw[] = {0x65, 0x88, 0x84};
  assert(AnnexBNalTypes(raw, sizeof raw).empty());

  Session session;
  session.join();
  session.core.onDiagnostic("video-publish-state", {{"source", 10}, {"oldState", 1}, {"newState", 3},
                                                    {"elapsedMs", 25}});
  assert(session.diagnostics.size() == 1);
  for (const std::string_view fragment : {R"("event":"video-publish-state")", R"("source":10)",
                                          R"("newState":3)", R"("elapsedMs":25)"}) {
    assert(session.diagnostics[0].find(fragment) != std::string::npos);
  }
  session.video(false);
  assert(session.diagnostics.size() == 1);
  session.video(true);
  session.video(false);
  assert(session.backend.video == 2 && session.diagnostics.size() == 2);
  for (const std::string_view fragment : {R"("event":"first-video-push")", R"("bytes":125)",
                                          R"("keyFrame":1)", R"("code":0)", R"("width":1280)",
                                          R"("height":720)", R"("fps":60)", R"("durationUs":)"}) {
    assert(session.diagnostics[1].find(fragment) != std::string::npos);
  }
  assert(session.diagnostics[1].find("nalTypes") == std::string::npos);
  assert(session.events.empty());

  session.core.stop();
  session.core.onDiagnostic("audio-publish-state", {{"newState", 3}});
  assert(session.diagnostics.size() == 2);
}

void TestFailures() {
  Session expired;
  expired.join();
  expired.core.onRequestToken();
  expired.expect(0, Type::State, R"("stage":"token-expired")");
  assert(expired.core.failed());

  Session encryption;
  encryption.join();
  encryption.core.onEncryptionError(7);
  encryption.expect(0, Type::State, R"("stage":"encryption")");
  encryption.expect(0, Type::State, R"("errorCode":7)");
  assert(encryption.core.failed());

  for (int connection : {1, 5}) {
    Session disconnected;
    disconnected.join();
    disconnected.core.onConnectionStateChanged(connection, 8);
    disconnected.expect(0, Type::State, R"("state":"failed")");
    disconnected.expect(0, Type::State, R"("reason":8)");
    assert(disconnected.core.failed());
  }
}

}  // namespace

int main() {
  TestProtocol();
  TestConfig();
  TestMediaAndStats();
  TestCallbacks();
  TestDiagnostics();
  TestFailures();
  std::puts("publisher_core.test: passed");
}
