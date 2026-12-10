import type { IAgoraRTC } from "agora-rtc-sdk-ng";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { AgoraSession, decodeAgoraSalt, prepareAgoraForViewerJoin } from "../src/client/agora/client";
import { AGORA_PAUSE_UNPUBLISH_MS, AgoraPublisher, clampAgoraProfile } from "../src/client/agora/publisher";
import { AgoraSubscriber } from "../src/client/agora/subscriber";
import { HostSfuRoute } from "../src/client/media/host-sfu-route";
import { ViewerSfuRoute } from "../src/client/media/viewer-sfu-route";
import { SfuPublisher } from "../src/client/sfu/publisher";
import { SfuSubscriber } from "../src/client/sfu/subscriber";
import { qualityEvidenceWindowFromMetrics } from "../src/client/media/viewer-quality-evidence";
import { DEFAULT_QUALITY_SETTINGS, clientMessageSchema, type ClientMessage } from "../src/shared/protocol";

// Debug stays off for every test except those that switch it on.
const debug = vi.hoisted(() => ({
  enabled: false,
  events: [] as Array<{ scope: string; event: string; details: Record<string, unknown> }>,
}));
vi.mock("../src/client/lib/debug", async (importOriginal) => ({
  ...await importOriginal<typeof import("../src/client/lib/debug")>(),
  get browserDebugEnabled() { return debug.enabled; },
  get browserDiagnosticsLevel() { return debug.enabled ? "debug" : "off"; },
  debugEvent: (scope: string, event: string, details: Record<string, unknown> = {}) => {
    if (debug.enabled) debug.events.push({ scope, event, details });
  },
}));

const saltBytes = Uint8Array.from({ length: 32 }, (_, index) => index);
const sfuConfig = {
  type: "sfu-config",
  revision: 1,
  publicationGeneration: "agora_publication_1",
  connectionId: "agora_connection_1",
  agora: {
    appId: "a".repeat(32),
    channel: "test-channel",
    token: "test-token",
    uid: 7,
    publisherUid: 8,
    codec: "vp8",
    audienceLevel: 1,
    encryption: { secret: "test-encryption-secret", salt: btoa(String.fromCharCode(...saltBytes)) },
  },
} as const;
const { agora, ...embeddedConfig } = sfuConfig;
const profile = {
  ...DEFAULT_QUALITY_SETTINGS,
  resolution: { width: 3840, height: 2160 },
  maxFramerate: 60,
  maxBitrate: 8_500_500,
  maxAudioBitrate: 128_500,
  degradationPreference: "maintain-resolution",
} as const;

class Track {
  enabled = true;
  readyState = "live";
  readonly stop = vi.fn(() => { this.readyState = "ended"; });
  readonly clone = vi.fn(() => new Track(this.kind, this.width, this.height));
  constructor(readonly kind: "video" | "audio", readonly width = 3840, readonly height = 2160) {}
  getSettings() { return { width: this.width, height: this.height }; }
}

class Stream {
  constructor(private tracks: Track[] = []) {}
  getTracks() { return [...this.tracks]; }
  getVideoTracks() { return this.tracks.filter(track => track.kind === "video"); }
  getAudioTracks() { return this.tracks.filter(track => track.kind === "audio"); }
  addTrack(track: Track) { this.tracks.push(track); }
  removeTrack(track: Track) { this.tracks = this.tracks.filter(current => current !== track); }
}

function stream(...tracks: Track[]): MediaStream {
  return new Stream(tracks) as unknown as MediaStream;
}

function emitter() {
  const listeners = new Map<string, Set<(...args: never[]) => void>>();
  return {
    on: vi.fn((event: string, listener: (...args: never[]) => void) => {
      if (!listeners.has(event)) listeners.set(event, new Set());
      listeners.get(event)!.add(listener);
    }),
    off: vi.fn((event: string, listener: (...args: never[]) => void) => listeners.get(event)?.delete(listener)),
    emit: (event: string, ...args: unknown[]) => {
      for (const listener of listeners.get(event) ?? []) listener(...args as never[]);
    },
  };
}

function mockSdk() {
  const reportedFrames = (framesDecoded: number, timestamp = 1_000) => new Map<string, object>([
    ["video", {
      id: "video", type: "inbound-rtp", kind: "video", framesDecoded, timestamp, codecId: "video-codec", transportId: "transport",
      frameWidth: 1920, frameHeight: 1080, bytesReceived: framesDecoded * 2_000, packetsReceived: framesDecoded * 4, packetsLost: 0,
    }],
    ["video-codec", { id: "video-codec", type: "codec", mimeType: "video/VP8", transportId: "transport" }],
    ["transport", { id: "transport", type: "transport" }],
  ]);
  const initialReceiver = { getStats: vi.fn(async () => reportedFrames(0)) };
  // Each sample advances two seconds and 60 decoded frames.
  let sample = 0;
  const nextReceiver = { getStats: vi.fn(async () => reportedFrames(3 + 60 * sample, 1_000 + 2_000 * sample++)) };
  const audioReceiver = { getStats: vi.fn(async () => new Map<string, object>([
    ["audio", { id: "audio", type: "inbound-rtp", kind: "audio", timestamp: 1_000, codecId: "audio-codec", transportId: "transport" }],
    ["audio-codec", { id: "audio-codec", type: "codec", mimeType: "audio/opus", transportId: "transport" }],
  ])) };
  const remoteVideo = {
    ...emitter(),
    getMediaStreamTrack: vi.fn(() => newVideo),
    getRTCRtpTransceiver: vi.fn(() => ({ receiver: initialReceiver })),
    play: vi.fn(),
  };
  const newVideo = new Track("video");
  const remoteAudio = {
    getMediaStreamTrack: vi.fn(() => newAudio),
    getRTCRtpTransceiver: vi.fn(() => ({ receiver: audioReceiver })),
    play: vi.fn(),
  };
  const newAudio = new Track("audio");
  const publisher = { uid: agora.publisherUid, hasVideo: true, hasAudio: true };
  const localVideo = {
    track: newVideo,
    close: vi.fn(() => localVideo.track.stop()),
    replaceTrack: vi.fn(async (track: Track, stopOldTrack: boolean) => {
      if (stopOldTrack) localVideo.track.stop();
      localVideo.track = track;
    }),
    setEncoderConfiguration: vi.fn(async (_config: object) => undefined),
    setOptimizationMode: vi.fn(async (_mode: string) => undefined),
    sender: {
      parameters: { encodings: [{}] } as { encodings: Array<Record<string, number>> },
      getParameters: vi.fn(() => structuredClone(localVideo.sender.parameters)),
      setParameters: vi.fn(async (parameters: { encodings: Array<Record<string, number>> }) => {
        localVideo.sender.parameters = parameters;
      }),
      getStats: vi.fn(async () => new Map<string, object>([
        ["out", { id: "out", type: "outbound-rtp", kind: "video", codecId: "codec", targetBitrate: 17_500_000,
          qualityLimitationReason: "bandwidth", encoderImplementation: "MediaFoundationVideoEncodeAccelerator" }],
        ["codec", { id: "codec", type: "codec", mimeType: "video/H264",
          sdpFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=640032" }],
      ])),
    },
    getRTCRtpTransceiver: vi.fn(() => ({ sender: localVideo.sender })),
  };
  const client = {
    ...emitter(),
    connectionState: "DISCONNECTED",
    remoteUsers: [publisher, { uid: 9, hasAudio: true, hasVideo: true }],
    setClientRole: vi.fn(async () => undefined),
    setEncryptionConfig: vi.fn(),
    join: vi.fn(async () => { client.state("CONNECTED"); }),
    leave: vi.fn(async () => { client.state("DISCONNECTED"); }),
    renewToken: vi.fn(async (_token: string) => undefined),
    publish: vi.fn(async (_tracks: object) => undefined),
    unpublish: vi.fn(async (_track: object) => undefined),
    subscribe: vi.fn(async (_user: object, kind: "audio" | "video") => kind === "audio" ? remoteAudio : remoteVideo),
    unsubscribe: vi.fn(async (_user: object, _kind: string) => undefined),
    getLocalVideoStats: vi.fn(() => ({
      sendResolutionWidth: 1920, sendResolutionHeight: 1080, sendFrameRate: 60,
      sendBitrate: 8_000_000, currentPacketLossRate: 0.01,
    })),
    getRemoteVideoStats: vi.fn(() => ({
      [publisher.uid]: {
        receiveResolutionWidth: 1920, receiveResolutionHeight: 1080, decodeFrameRate: 55,
        receiveBitrate: 8_000_000, receivePacketsLost: 10, currentPacketLossRate: 0.02,
        end2EndDelay: 250, freezeRate: 0.05, codecType: "VP8",
      },
    })),
    getRemoteAudioStats: vi.fn(() => ({
      [publisher.uid]: { receiveBitrate: 126_000, currentPacketLossRate: 0.01, codecType: "opus" },
    })),
    state(state: string) {
      const previous = client.connectionState;
      client.connectionState = state;
      client.emit("connection-state-change", state, previous);
    },
  };
  const parameters = new Map<string, unknown>([["FIRST_H264_PROFILE_LEVEL_ID", "42001f"], ["ENABLE_ENCODED_TRANSFORM", false]]);
  const sdk = {
    disableLogUpload: vi.fn(),
    setLogLevel: vi.fn(),
    setParameter: vi.fn((key: string, value: unknown) => { parameters.set(key, value); }),
    getParameter: vi.fn((key: string) => parameters.get(key)),
    createClient: vi.fn(() => client),
    createCustomVideoTrack: vi.fn(({ mediaStreamTrack }: { mediaStreamTrack: Track }) => {
      localVideo.track = mediaStreamTrack;
      return localVideo;
    }),
    createCustomAudioTrack: vi.fn(({ mediaStreamTrack }: { mediaStreamTrack: Track }) => ({
      track: mediaStreamTrack,
      close: vi.fn(() => mediaStreamTrack.stop()),
    })),
  };
  const loadSdk = vi.fn(async () => sdk as unknown as IAgoraRTC);
  return { sdk, client, loadSdk, localVideo, publisher, remoteVideo, remoteAudio, initialReceiver, nextReceiver };
}

function publisherEvents() {
  return { send: vi.fn((_message: ClientMessage) => true), onDisconnected: vi.fn(), onStats: vi.fn() };
}

function subscriberEvents() {
  return {
    ...publisherEvents(),
    onStream: vi.fn((_: MediaStream | null) => undefined),
    onVideoAvailability: vi.fn(),
    onFirstDecodedFrame: vi.fn(() => true),
    onState: vi.fn(),
  };
}

beforeEach(() => {
  vi.useFakeTimers();
  vi.stubGlobal("MediaStream", Stream);
});

afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  vi.useRealTimers();
  debug.enabled = false;
  debug.events.length = 0;
});

const h264Config = { ...sfuConfig, agora: { ...agora, codec: "h264" } } as const;

function stubBrowserH264(...fmtps: string[]): void {
  vi.stubGlobal("RTCRtpSender", {
    getCapabilities: () => ({ codecs: fmtps.map(sdpFmtpLine => ({ mimeType: "video/H264", clockRate: 90_000, sdpFmtpLine })) }),
  });
}

describe("Agora session", () => {
  it("loads the SDK before a Viewer joins an Agora Site and lets every failure join anyway", async () => {
    debug.enabled = true;
    const { loadSdk, sdk } = mockSdk();
    await prepareAgoraForViewerJoin(async () => ({ agoraRelay: true }), loadSdk);
    expect(sdk.disableLogUpload).toHaveBeenCalledOnce();
    const unused = vi.fn(() => Promise.reject(new Error("unused")));
    await prepareAgoraForViewerJoin(async () => ({ agoraRelay: false }), unused);
    await prepareAgoraForViewerJoin(() => Promise.reject(new Error("capabilities")), unused);
    expect(unused).not.toHaveBeenCalled();
    await expect(prepareAgoraForViewerJoin(async () => ({ agoraRelay: true }), () => Promise.reject(new Error("offline"))))
      .resolves.toBeUndefined();
    expect(debug.events.filter(entry => entry.event === "sdk-preloaded").map(entry => entry.details.loaded))
      .toEqual([true, false]);
  });

  it("loads only for an Agora config, encrypts before join, refreshes the current revision and renews only changed tokens", async () => {
    const { loadSdk, sdk, client } = mockSdk();
    const onRefreshRequired = vi.fn();
    const onFailure = vi.fn();
    const session = new AgoraSession("host", { loadSdk, onRefreshRequired, onFailure });
    expect(() => decodeAgoraSalt("AA==")).toThrow();
    expect(() => decodeAgoraSalt("!invalid")).toThrow();
    expect(await session.connect(embeddedConfig)).toBe(false);
    expect(loadSdk).not.toHaveBeenCalled();
    expect(await session.connect(sfuConfig)).toBe(true);
    expect(sdk.disableLogUpload).toHaveBeenCalledOnce();
    expect(sdk.setLogLevel).toHaveBeenCalledWith(2);
    expect(sdk.createClient).toHaveBeenCalledWith({ mode: "live", codec: "vp8" });
    expect(client.setClientRole).toHaveBeenCalledWith("host");
    expect(client.setEncryptionConfig).toHaveBeenCalledWith("aes-128-gcm2", agora.encryption.secret, saltBytes);
    expect(client.setEncryptionConfig).toHaveBeenCalledBefore(client.join);
    expect(client.join).toHaveBeenCalledWith(agora.appId, agora.channel, agora.token, agora.uid);
    session.updateConfig({ ...embeddedConfig, revision: 2 });
    client.emit("token-privilege-will-expire");
    expect(onRefreshRequired).toHaveBeenCalledWith(2);
    expect(session.agora).toEqual(agora);
    session.updateConfig({ ...sfuConfig, revision: 2 });
    await vi.advanceTimersByTimeAsync(0);
    expect(client.renewToken).not.toHaveBeenCalled();
    session.updateConfig({ ...sfuConfig, revision: 2, agora: { ...agora, token: "renewed" } });
    await vi.advanceTimersByTimeAsync(0);
    expect(client.renewToken).toHaveBeenCalledExactlyOnceWith("renewed");
    client.emit("crypt-error");
    expect(onFailure).toHaveBeenCalledOnce();
    await session.disconnect();
    expect(client.leave).toHaveBeenCalledOnce();
    client.emit("crypt-error");
    expect(onFailure).toHaveBeenCalledOnce();
  });

  it("allows transient reconnect, fails on expired grace and distinguishes intentional leave", async () => {
    const { loadSdk, client } = mockSdk();
    const onFailure = vi.fn();
    const session = new AgoraSession("host", { loadSdk, onRefreshRequired: vi.fn(), onFailure, reconnectGraceMs: 100 });
    await session.connect(sfuConfig);
    client.state("RECONNECTING");
    await vi.advanceTimersByTimeAsync(99);
    client.state("CONNECTED");
    await vi.advanceTimersByTimeAsync(1);
    expect(onFailure).not.toHaveBeenCalled();
    client.state("RECONNECTING");
    await vi.advanceTimersByTimeAsync(100);
    expect(onFailure).toHaveBeenCalledTimes(1);
    client.state("DISCONNECTED");
    expect(onFailure).toHaveBeenCalledTimes(2);
    client.emit("token-privilege-did-expire");
    expect(onFailure).toHaveBeenCalledTimes(3);
    await session.disconnect();
    expect(onFailure).toHaveBeenCalledTimes(3);
  });

  it("asks Agora for H.264 High (64001f) only when a High-capable host publishes H.264", async () => {
    const options = { onRefreshRequired: vi.fn(), onFailure: vi.fn() };
    stubBrowserH264(
      "level-asymmetry-allowed=1;packetization-mode=0;profile-level-id=640032",
      "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
      "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=640033",
    );
    const host = mockSdk();
    await new AgoraSession("host", { ...options, loadSdk: host.loadSdk }).connect(h264Config);
    expect(host.sdk.setParameter).toHaveBeenCalledExactlyOnceWith("H264_PROFILE_LEVEL_ID", "64001f");
    expect(host.sdk.setParameter).toHaveBeenCalledBefore(host.sdk.createClient);
    for (const [role, config] of [["audience", h264Config], ["host", sfuConfig]] as const) {
      const other = mockSdk();
      await new AgoraSession(role, { ...options, loadSdk: other.loadSdk }).connect(config);
      expect(other.sdk.setParameter).not.toHaveBeenCalled();
    }
    // Without a High send profile (software H.264) the SDK default stays.
    stubBrowserH264("level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f");
    const software = mockSdk();
    await new AgoraSession("host", { ...options, loadSdk: software.loadSdk }).connect(h264Config);
    expect(software.sdk.setParameter).not.toHaveBeenCalled();
  });
});

describe("Agora publisher", () => {
  it("publishes owned clones at no more than 1080p, with SDK bitrates in Kbps and a single signaled layer", async () => {
    const { loadSdk, sdk, client, localVideo } = mockSdk();
    const events = publisherEvents();
    const publisher = new AgoraPublisher(events, { loadSdk });
    const video = new Track("video");
    const audio = new Track("audio");
    const portrait = clampAgoraProfile({ ...profile, resolution: { width: 2160, height: 3840 } });
    expect(portrait.resolution).toEqual({ width: 607, height: 1080 });
    expect(await publisher.connect(sfuConfig)).toBe(true);
    expect(await publisher.activate(stream(video, audio), profile)).toBe(true);
    const videoClone = video.clone.mock.results[0]!.value;
    const audioClone = audio.clone.mock.results[0]!.value;
    // A received track (the App's native preview) rejects size and rate
    // constraints, so only bitrates reach the SDK; the sender caps the rest.
    expect(sdk.createCustomVideoTrack).toHaveBeenCalledWith({
      mediaStreamTrack: videoClone, bitrateMin: 100, bitrateMax: 8501, optimizationMode: "detail",
    });
    expect(localVideo.sender.parameters.encodings[0]).toEqual({ scaleResolutionDownBy: 2, maxFramerate: 60 });
    expect(sdk.createCustomAudioTrack).toHaveBeenCalledWith({
      mediaStreamTrack: audioClone, encoderConfig: { bitrate: 129, stereo: true },
    });
    const sent = events.send.mock.calls[0]![0];
    expect(clientMessageSchema.parse(sent)).toEqual({
      ...embeddedConfig, type: "sfu-signal", kind: "media",
      media: { codec: "vp8", layers: [{ rid: "", width: 1920, height: 1080, bitrate: 8_500_500 }], audio: true, audioBitrate: 129_000 },
    });
    expect(client.publish).toHaveBeenCalledBefore(events.send);
    publisher.setPaused(true);
    expect([videoClone.enabled, audioClone.enabled, video.enabled, audio.enabled]).toEqual([false, false, true, true]);
    expect(client.unpublish).not.toHaveBeenCalled();
    expect(client.publish).toHaveBeenCalledOnce();
    publisher.setPaused(false);
    expect([videoClone.enabled, audioClone.enabled]).toEqual([true, true]);
    await vi.advanceTimersByTimeAsync(2_000);
    expect(events.onStats).toHaveBeenCalledWith(expect.objectContaining({
      frameWidth: 1920, frameHeight: 1080, framesPerSecond: 60, bitrateKbps: 8000, nativeEdgeQualityState: "unknown",
    }));

    const replacementVideo = new Track("video", 1600, 900);
    const replacementAudio = new Track("audio");
    const oldAudio = sdk.createCustomAudioTrack.mock.results[0]!.value;
    publisher.setPaused(true);
    expect(await publisher.replaceStream(stream(replacementVideo, replacementAudio))).toBe(true);
    expect(localVideo.replaceTrack).toHaveBeenCalledWith(replacementVideo.clone.mock.results[0]!.value, true);
    expect(client.unpublish).toHaveBeenCalledExactlyOnceWith(oldAudio);
    expect(oldAudio.close).toHaveBeenCalledOnce();
    expect(client.publish).toHaveBeenLastCalledWith(sdk.createCustomAudioTrack.mock.results[1]!.value);
    expect(localVideo.track.enabled).toBe(false);
    expect(replacementAudio.clone.mock.results[0]!.value.enabled).toBe(false);
    expect(events.send).toHaveBeenLastCalledWith(expect.objectContaining({
      media: expect.objectContaining({ layers: [expect.objectContaining({ width: 1600, height: 900 })], audio: true }),
    }));
    expect(localVideo.sender.parameters.encodings[0]).toEqual({ scaleResolutionDownBy: 1, maxFramerate: 60 });
    expect(await publisher.replaceStream(stream(replacementVideo, replacementAudio))).toBe(true);
    expect(client.unpublish).toHaveBeenCalledOnce();
    expect(client.publish).toHaveBeenCalledTimes(2);
    expect(await publisher.replaceStream(stream(replacementVideo))).toBe(true);
    expect(events.send).toHaveBeenLastCalledWith(expect.objectContaining({ media: expect.objectContaining({ audio: false }) }));

    localVideo.setOptimizationMode.mockRejectedValueOnce(new Error("unsupported"));
    expect(await publisher.updateProfile({
      ...profile, resolution: { width: 1280, height: 720 }, maxBitrate: 3_600_000, degradationPreference: "balanced",
    })).toBe(true);
    expect(localVideo.setEncoderConfiguration).toHaveBeenLastCalledWith({ bitrateMin: 100, bitrateMax: 3600 });
    expect(localVideo.sender.parameters.encodings[0]).toEqual({ scaleResolutionDownBy: 1.25, maxFramerate: 60 });
    expect(localVideo.setOptimizationMode).toHaveBeenLastCalledWith("balanced");
    expect(events.send).toHaveBeenLastCalledWith(expect.objectContaining({
      kind: "media", media: expect.objectContaining({ layers: [{ rid: "", width: 1280, height: 720, bitrate: 3_600_000 }] }),
    }));
    expect(await publisher.updateProfile({ ...profile, degradationPreference: "maintain-framerate" })).toBe(true);
    expect(localVideo.setOptimizationMode).toHaveBeenLastCalledWith("motion");
    await publisher.disconnect();
    for (const source of [video, audio, replacementVideo, replacementAudio]) expect(source.stop).not.toHaveBeenCalled();
  });

  it("records the uplink limits and SDK switches in Debug without relying on quality evidence", async () => {
    debug.enabled = true;
    stubBrowserH264("level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=640032");
    const { loadSdk, client, localVideo } = mockSdk();
    // The SDK applies a server-pushed 18 Mbps limit to the sender cap.
    Object.assign(localVideo, { _forceBitrateLimit: { max_bitrate: 18_000, min_bitrate: 100 } });
    localVideo.sender.parameters = { encodings: [{ maxBitrate: 18_000_000 }] };
    client.getLocalVideoStats.mockReturnValue({
      sendResolutionWidth: 1920, sendResolutionHeight: 1080, sendFrameRate: 59, sendBitrate: 17_000_000,
      currentPacketLossRate: 0, targetSendBitrate: 17_500_000, captureFrameRate: 60, encodeDelay: 4, codecType: "H264",
    } as ReturnType<typeof client.getLocalVideoStats>);
    const publisher = new AgoraPublisher({ send: vi.fn(() => true), onDisconnected: vi.fn() }, { loadSdk });
    expect(await publisher.connect(h264Config)).toBe(true);
    client.emit("exception", { code: 2003, msg: "SEND_VIDEO_BITRATE_TOO_LOW", uid: 7 });
    expect(await publisher.activate(stream(new Track("video")), profile)).toBe(true);
    await vi.advanceTimersByTimeAsync(2_000);

    const recorded = (scope: string, event: string) => debug.events.filter(entry => entry.scope === scope && entry.event === event);
    expect(recorded("agora", "connection-state")[0]!.details).toEqual(
      { role: "host", state: "CONNECTED", previous: "DISCONNECTED", reason: null });
    expect(recorded("agora", "exception")[0]!.details).toEqual(
      { role: "host", code: 2003, message: "SEND_VIDEO_BITRATE_TOO_LOW" });
    expect(recorded("agora", "sender")[0]!.details).toEqual({
      connectionId: sfuConfig.connectionId, publicationGeneration: sfuConfig.publicationGeneration, role: "agora-send",
      requestedBitrate: 8_500_500, encodingMaxBitrate: 18_000_000, serverMaxKbps: 18_000,
      targetSendBitrate: 17_500_000, sendBitrate: 17_000_000, sendFrameRate: 59, captureFrameRate: 60, encodeDelay: 4,
      sendResolution: "1920x1080", codecType: "H264",
      h264Profile: "64001f", h264FirstProfile: "42001f", encodedTransform: false,
      serverH264Profiles: null, serverVideoFeedbacks: null,
    });
    expect(recorded("webrtc", "stats")[0]!.details).toMatchObject({
      role: "agora-send", connectionId: sfuConfig.connectionId,
      stats: expect.arrayContaining([
        expect.objectContaining({ type: "outbound-rtp", targetBitrate: 17_500_000, qualityLimitationReason: "bandwidth" }),
        expect.objectContaining({ type: "codec", sdpFmtpLine: expect.stringContaining("profile-level-id=640032") }),
      ]),
    });
    await publisher.disconnect();
  });

  it("records the SDK's gateway recv H.264 profiles and feedbacks before profile filtering", async () => {
    debug.enabled = true;
    stubBrowserH264("level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=640033");
    const { loadSdk, client } = mockSdk();
    const h264 = (profileId: string, mode: string) => ({
      rtpMap: { encodingName: "H264" },
      fmtp: { parameters: { "profile-level-id": profileId, "packetization-mode": mode } },
    });
    const baseline = {
      ...h264("42001F", "1"),
      rtcpFeedbacks: [{ type: "goog-remb" }, { type: "nack" }, { type: "nack", parameter: "pli" }],
    };
    const remoteSDP = {
      get rtpCapabilities() { throw new Error("The SDK getter clones the capabilities"); },
      _rtpCapabilities: {
        send: { videoCodecs: [h264("640033", "1")] },
        recv: { videoCodecs: [
          baseline, baseline, h264("42001f", "0"),
          { ...h264("640032", "1"), rtcpFeedbacks: [{ type: "transport-cc" }, { type: "ccm", parameter: "fir" }] },
          { rtpMap: { encodingName: "H264" }, fmtp: { parameters: {} }, rtcpFeedbacks: [] },
          { rtpMap: { encodingName: "VP8" }, rtcpFeedbacks: [{ type: "rrtr" }] },
        ] },
      },
    };
    Object.assign(client, { _p2pChannel: { connection: { remoteSDP } } });
    const publisher = new AgoraPublisher(publisherEvents(), { loadSdk });
    expect(await publisher.connect(h264Config)).toBe(true);
    expect(await publisher.activate(stream(new Track("video")), profile)).toBe(true);
    await vi.advanceTimersByTimeAsync(2_000);
    expect(debug.events.find(entry => entry.scope === "agora" && entry.event === "sender")?.details).toMatchObject({
      h264Profile: "64001f",
      serverH264Profiles: ["42001f", "42001f;pm=0", "640032", "unknown"],
      serverVideoFeedbacks: ["goog-remb", "nack", "nack pli", "transport-cc", "ccm fir"],
    });
    await publisher.disconnect();
  });
});

describe("Agora publisher pause", () => {
  it("holds the SDK and its sender to the per-edge upload cap and leaves N while withdrawn", async () => {
    const { loadSdk, client, localVideo } = mockSdk();
    const onUploadState = vi.fn(async () => undefined);
    const publisher = new AgoraPublisher({ ...publisherEvents(), onUploadState }, { loadSdk });
    expect(await publisher.connect(sfuConfig)).toBe(true);
    expect(await publisher.activate(stream(new Track("video"), new Track("audio")), profile)).toBe(true);
    expect(onUploadState).toHaveBeenCalledBefore(client.publish);
    expect(onUploadState).toHaveBeenLastCalledWith({ activeCount: 1, hasShareAudio: true });

    publisher.setUploadLimit(4_000_000);
    await vi.waitFor(() => expect(localVideo.setEncoderConfiguration).toHaveBeenLastCalledWith({ bitrateMin: 100, bitrateMax: 4000 }));
    expect(localVideo.sender.parameters.encodings[0]!.maxBitrate).toBe(4_000_000);
    // An SDK reconnection or strategy change cannot lift the sender above the cap.
    localVideo.sender.parameters.encodings[0]!.maxBitrate = 8_000_000;
    await vi.advanceTimersByTimeAsync(2_000);
    expect(localVideo.sender.parameters.encodings[0]!.maxBitrate).toBe(4_000_000);

    publisher.setPaused(true);
    await vi.advanceTimersByTimeAsync(AGORA_PAUSE_UNPUBLISH_MS);
    expect(client.unpublish).toHaveBeenCalledOnce();
    expect(onUploadState).toHaveBeenLastCalledWith({ activeCount: 0, hasShareAudio: true });
    const publishes = client.publish.mock.calls.length;
    publisher.setPaused(false);
    await vi.advanceTimersByTimeAsync(0);
    expect(onUploadState).toHaveBeenLastCalledWith({ activeCount: 1, hasShareAudio: true });
    expect(client.publish).toHaveBeenCalledTimes(publishes + 1);
    expect(localVideo.setEncoderConfiguration).toHaveBeenLastCalledWith({ bitrateMin: 100, bitrateMax: 4000 });
    expect(localVideo.sender.parameters.encodings[0]!.maxBitrate).toBe(4_000_000);
  });

  it("withdraws the publication after a three-minute pause and republishes the same tracks on resume", async () => {
    const { loadSdk, sdk, client, localVideo } = mockSdk();
    const events = publisherEvents();
    const publisher = new AgoraPublisher(events, { loadSdk });
    expect(await publisher.connect(sfuConfig)).toBe(true);
    expect(await publisher.activate(stream(new Track("video"), new Track("audio")), profile)).toBe(true);
    const localAudio = sdk.createCustomAudioTrack.mock.results[0]!.value;

    publisher.setPaused(true);
    await vi.advanceTimersByTimeAsync(AGORA_PAUSE_UNPUBLISH_MS - 1);
    publisher.setPaused(false);
    publisher.setPaused(true);
    await vi.advanceTimersByTimeAsync(AGORA_PAUSE_UNPUBLISH_MS - 1);
    expect(client.unpublish).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(1);
    expect(client.unpublish).toHaveBeenCalledExactlyOnceWith([localVideo, localAudio]);

    // A source change while withdrawn neither unpublishes nor publishes early.
    expect(await publisher.replaceStream(stream(new Track("video"), new Track("audio")))).toBe(true);
    const nextAudio = sdk.createCustomAudioTrack.mock.results[1]!.value;
    expect(client.unpublish).toHaveBeenCalledOnce();
    expect(client.publish).toHaveBeenCalledOnce();

    publisher.setPaused(false);
    await vi.advanceTimersByTimeAsync(0);
    expect(client.publish).toHaveBeenLastCalledWith([localVideo, nextAudio]);
    expect(events.onDisconnected).not.toHaveBeenCalled();

    publisher.setPaused(true);
    await vi.advanceTimersByTimeAsync(AGORA_PAUSE_UNPUBLISH_MS);
    client.publish.mockRejectedValueOnce(new Error("publish failed"));
    publisher.setPaused(false);
    await vi.advanceTimersByTimeAsync(0);
    expect(events.onDisconnected).toHaveBeenCalledOnce();
    expect(publisher.getFailureStage()).toBe("video-publish");
  });
});

describe("Agora subscriber", () => {
  it("follows only the publisher, combines picture and audio, and proves decoded frames on the updated receiver", async () => {
    const mock = mockSdk();
    const { client, publisher, remoteVideo, remoteAudio, initialReceiver, nextReceiver } = mock;
    const events = subscriberEvents();
    const subscriber = new AgoraSubscriber(events, mock);
    expect(await subscriber.connect(sfuConfig)).toBe(true);
    expect(client.setClientRole).toHaveBeenCalledWith("audience", { level: 1 });
    expect(subscriber.activate()).toBe(true);
    subscriber.armDecodedFrameProof();
    await vi.advanceTimersByTimeAsync(0);
    expect(client.subscribe.mock.calls).toEqual([[publisher, "video"], [publisher, "audio"]]);
    expect(events.onStream.mock.lastCall![0]!.getTracks()).toEqual([
      remoteVideo.getMediaStreamTrack(), remoteAudio.getMediaStreamTrack(),
    ]);
    expect(remoteAudio.play).not.toHaveBeenCalled();
    expect(initialReceiver.getStats).toHaveBeenCalled();
    expect(events.onFirstDecodedFrame).not.toHaveBeenCalled();
    remoteVideo.emit("transceiver-updated", { receiver: nextReceiver });
    await vi.advanceTimersByTimeAsync(0);
    expect(nextReceiver.getStats).toHaveBeenCalledOnce();
    expect(events.onFirstDecodedFrame).toHaveBeenCalledOnce();
    // The first stats sample sets the baseline; the second has a full window.
    await vi.advanceTimersByTimeAsync(4_000);
    expect(events.onStats).toHaveBeenLastCalledWith(expect.objectContaining({
      sampleWindowMs: 2_000, frameWidth: 1920, frameHeight: 1080, intervalFramesDecoded: 60,
      codec: "video/VP8", audioCodec: "audio/opus", endToEndDelayMs: 250, freezePercent: 5,
    }));
    // The Host's viewer table shows only what this report builder accepts.
    expect(qualityEvidenceWindowFromMetrics(events.onStats.mock.lastCall![0])).not.toBeNull();
    publisher.hasAudio = false;
    client.emit("user-unpublished", publisher, "audio");
    expect(events.onStream.mock.lastCall![0]!.getAudioTracks()).toHaveLength(0);
    client.emit("user-published", client.remoteUsers[1], "audio");
    await vi.advanceTimersByTimeAsync(0);
    expect(client.subscribe).toHaveBeenCalledTimes(2);
    publisher.hasAudio = true;
    client.emit("user-published", publisher, "audio");
    await vi.advanceTimersByTimeAsync(0);
    expect(events.onStream.mock.lastCall![0]!.getAudioTracks()).toHaveLength(1);
    client.emit("user-left", publisher);
    expect(events.onVideoAvailability).toHaveBeenLastCalledWith(false);
    expect(subscriber.getRemoteInput()).toBeNull();
    await subscriber.disconnect();
  });

  it("re-subscribes locally and re-applies role and encryption when a channel rejoin is needed", async () => {
    const mock = mockSdk();
    const { client, publisher } = mock;
    const events = subscriberEvents();
    const subscriber = new AgoraSubscriber(events, mock);
    expect(await subscriber.connect({ ...sfuConfig, agora: { ...agora, audienceLevel: 2 } })).toBe(true);
    subscriber.activate();
    await vi.advanceTimersByTimeAsync(0);
    expect(subscriber.reconnect()).toBe(true);
    await vi.advanceTimersByTimeAsync(0);
    expect(client.unsubscribe.mock.calls).toEqual([[publisher, "video"], [publisher, "audio"]]);
    expect(client.subscribe).toHaveBeenCalledTimes(4);
    expect(client.join).toHaveBeenCalledOnce();
    client.emit("token-privilege-will-expire");
    expect(events.send).toHaveBeenCalledExactlyOnceWith({ type: "refresh-sfu", revision: 1 });
    subscriber.updateConfig({ ...sfuConfig, agora: { ...agora, audienceLevel: 2, token: "renewed" } });
    await vi.advanceTimersByTimeAsync(0);
    expect(client.renewToken).toHaveBeenCalledExactlyOnceWith("renewed");
    client.state("RECONNECTING");
    expect(subscriber.reconnect()).toBe(true);
    await vi.advanceTimersByTimeAsync(0);
    expect(client.leave).toHaveBeenCalledOnce();
    expect(client.setClientRole).toHaveBeenLastCalledWith("audience", { level: 2 });
    expect(client.setEncryptionConfig).toHaveBeenCalledTimes(2);
    expect(client.leave.mock.invocationCallOrder[0]).toBeLessThan(client.setEncryptionConfig.mock.invocationCallOrder[1]!);
    expect(client.setEncryptionConfig.mock.invocationCallOrder[1]).toBeLessThan(client.join.mock.invocationCallOrder[1]!);
    expect(client.join).toHaveBeenLastCalledWith(agora.appId, agora.channel, "renewed", agora.uid);
    expect(client.subscribe).toHaveBeenCalledTimes(6);
    expect(events.onDisconnected).not.toHaveBeenCalled();
    expect(events.send).toHaveBeenCalledOnce();
    await subscriber.disconnect();
  });

  it("records publish, subscribe and first-picture evidence in Debug without uids until the picture is proven", async () => {
    debug.enabled = true;
    const mock = mockSdk();
    const { client, publisher, remoteVideo, nextReceiver } = mock;
    const events = subscriberEvents();
    const subscriber = new AgoraSubscriber(events, mock);
    expect(await subscriber.connect(sfuConfig)).toBe(true);
    client.emit("user-joined", publisher);
    expect(subscriber.activate()).toBe(true);
    subscriber.armDecodedFrameProof();
    client.emit("user-published", client.remoteUsers[1], "video");
    await vi.advanceTimersByTimeAsync(4_000);
    const recorded = (event: string) => debug.events.filter(entry => entry.scope === "agora" && entry.event === event);
    expect(recorded("user-joined")[0]!.details).toEqual({ publisher: true, hasVideo: true, hasAudio: true });
    expect(recorded("user-published")[0]!.details).toEqual({ kind: "video", publisher: false, hasVideo: true, hasAudio: true });
    expect(recorded("subscriber-activated")[0]!.details).toEqual({
      connectionState: "CONNECTED", remoteUsers: 2, publisher: true, hasVideo: true, hasAudio: true,
    });
    expect(recorded("subscribe-started").map(entry => entry.details)).toEqual([{ kind: "video" }, { kind: "audio" }]);
    expect(recorded("subscribe-completed").map(entry => entry.details)).toEqual([{ kind: "video" }, { kind: "audio" }]);
    expect(recorded("video-track")[0]!.details).toEqual({ video: true, receiver: true });
    expect(recorded("first-frame-wait")).toHaveLength(2);
    expect(recorded("first-frame-wait")[1]!.details).toMatchObject({
      elapsedMs: 4_000, connectionState: "CONNECTED", publisher: true, hasVideo: true, videoSubscribed: true,
      audioSubscribed: true, receiver: true, receiveBitrate: 8_000_000, decodeFrameRate: 55,
      audioReceiveBitrate: 126_000, framesDecoded: 0, bytesReceived: 0,
    });
    remoteVideo.emit("transceiver-updated", { receiver: nextReceiver });
    await vi.advanceTimersByTimeAsync(0);
    expect(events.onFirstDecodedFrame).toHaveBeenCalledOnce();
    expect(recorded("transceiver-updated")[0]!.details).toEqual({ receiver: true });
    expect(recorded("first-frame-proven")[0]!.details).toEqual({ elapsedMs: 4_000 });
    await vi.advanceTimersByTimeAsync(10_000);
    expect(recorded("first-frame-wait")).toHaveLength(2);
    expect(JSON.stringify(debug.events)).not.toMatch(/"uid"/);
    await subscriber.disconnect();
  });

  it("bounds the first-picture samples and stops them on disconnect", async () => {
    debug.enabled = true;
    const mock = mockSdk();
    const subscriber = new AgoraSubscriber(subscriberEvents(), mock);
    expect(await subscriber.connect(sfuConfig)).toBe(true);
    subscriber.activate();
    subscriber.armDecodedFrameProof();
    await vi.advanceTimersByTimeAsync(60_000);
    const samples = () => debug.events.filter(entry => entry.event === "first-frame-wait").length;
    expect(samples()).toBe(15);
    const second = new AgoraSubscriber(subscriberEvents(), mockSdk());
    expect(await second.connect(sfuConfig)).toBe(true);
    second.activate();
    await vi.advanceTimersByTimeAsync(2_000);
    expect(samples()).toBe(16);
    await second.disconnect();
    await vi.advanceTimersByTimeAsync(10_000);
    expect(samples()).toBe(16);
    await subscriber.disconnect();
  });
});

describe("Agora SFU routes", () => {
  const hostAssignment = {
    upstream: { kind: "none" }, childPeerIds: [],
    sfuPublicationGeneration: sfuConfig.publicationGeneration,
  } as const;
  const candidate = {
    childPeerId: "viewer_agora_123", connectionId: sfuConfig.connectionId,
    transport: "sfu", qualityProbe: false,
  } as const;

  it.each([sfuConfig, embeddedConfig])("passes received config to Host and Viewer factories", async config => {
    const mock = mockSdk();
    const send = vi.fn((_message: ClientMessage) => true);
    const hostFactory = vi.fn((onDisconnected, onStats, received) => {
      const transport = received.agora
        ? new AgoraPublisher({ send, onDisconnected, onStats }, mock)
        : new SfuPublisher({ send, onDisconnected, onStats });
      if (transport instanceof SfuPublisher) vi.spyOn(transport, "connect").mockResolvedValue(false);
      return transport;
    });
    const hostRoute = new HostSfuRoute({
      getStream: () => stream(new Track("video")), getProfile: () => profile, getVideoCodec: () => "h264",
      reconcileChildren: vi.fn(), send, createPublisher: hostFactory,
    });
    await hostRoute.acceptAndWait({ phase: "active", revision: 1, assignment: { ...hostAssignment, childPeerIds: [] } });
    await hostRoute.acceptConfig(config);
    expect(hostFactory).toHaveBeenCalledExactlyOnceWith(expect.any(Function), expect.any(Function), config, expect.any(Function));
    expect(hostFactory.mock.results[0]!.value).toBeInstanceOf("agora" in config ? AgoraPublisher : SfuPublisher);
    await hostRoute.disconnect();

    const viewerFactory = vi.fn((events, received) => {
      const transport = received.agora ? new AgoraSubscriber(events, mock) : new SfuSubscriber(events);
      if (transport instanceof SfuSubscriber) vi.spyOn(transport, "connect").mockResolvedValue(false);
      return transport;
    });
    const onSfuStream = vi.fn();
    const viewerRoute = new ViewerSfuRoute(candidate.childPeerId, {
      activatePeer: vi.fn(), send, onSfuStream, createSubscriber: viewerFactory,
    });
    const assignment = { ...hostAssignment, upstream: { kind: "sfu" as const }, childPeerIds: [] };
    viewerRoute.accept({ phase: "prepare", revision: 1, assignment, candidate });
    await viewerRoute.acceptConfig(config);
    expect(viewerFactory).toHaveBeenCalledExactlyOnceWith(expect.any(Object), config);
    expect(viewerFactory.mock.results[0]!.value).toBeInstanceOf("agora" in config ? AgoraSubscriber : SfuSubscriber);
    if ("agora" in config) {
      await vi.advanceTimersByTimeAsync(0);
      mock.remoteVideo.emit("transceiver-updated", { receiver: mock.nextReceiver });
      await vi.advanceTimersByTimeAsync(0);
      expect(send).toHaveBeenCalledWith({ type: "route-ready", phase: "prepare", revision: 1 });
      viewerRoute.accept({ phase: "active", revision: 1, assignment });
      await vi.advanceTimersByTimeAsync(0);
      expect(onSfuStream).toHaveBeenCalledWith(expect.any(Stream), assignment, true, 1, "agora");
    } else expect(mock.loadSdk).not.toHaveBeenCalled();
    await viewerRoute.disconnect();
  });

  it("replaces a recovered native preview and retires the Agora publication without signaling a failure", async () => {
    const mock = mockSdk();
    const send = vi.fn((_message: ClientMessage) => true);
    const originalPreview = stream(new Track("video"));
    const route = new HostSfuRoute({
      getStream: () => originalPreview, getProfile: () => profile, getVideoCodec: () => "h264",
      reconcileChildren: vi.fn(), send,
      createPublisher: (onDisconnected, onStats) => new AgoraPublisher({ send, onDisconnected, onStats }, mock),
    });
    const assignment = { ...hostAssignment, childPeerIds: [] };
    await route.acceptAndWait({ phase: "active", revision: 1, assignment });
    await route.acceptConfig(sfuConfig);
    expect(route.isAgoraPublishing()).toBe(true);
    const recoveredPreview = new Track("video");
    expect(await route.replaceAgoraPreview(stream(recoveredPreview))).toBe(true);
    expect(mock.localVideo.replaceTrack).toHaveBeenLastCalledWith(recoveredPreview.clone.mock.results[0]!.value, true);
    await route.acceptAndWait({ phase: "active", revision: 2, assignment });
    send.mockClear();
    mock.client.emit("token-privilege-will-expire");
    expect(send).toHaveBeenCalledExactlyOnceWith({ type: "refresh-sfu", revision: 2 });
    await route.acceptConfig({ ...sfuConfig, revision: 2, agora: { ...agora, token: "renewed" } });
    expect(mock.client.renewToken).toHaveBeenCalledExactlyOnceWith("renewed");
    send.mockClear();
    await route.retireAgoraPublication();
    expect(route.isAgoraPublishing()).toBe(false);
    expect(mock.client.leave).toHaveBeenCalledOnce();
    // Room voice can hold this publication generation across quota cutover.
    await route.acceptAndWait({ phase: "active", revision: 3, assignment });
    await route.acceptConfig({ ...sfuConfig, revision: 3 });
    expect(send).not.toHaveBeenCalled();
    expect(mock.loadSdk).toHaveBeenCalledOnce();
    await route.disconnect();
  });
});
