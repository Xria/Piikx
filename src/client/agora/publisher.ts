import type {
  IAgoraRTCClient,
  ILocalAudioTrack,
  ILocalVideoTrack,
  LocalVideoTrackStats,
  VideoEncoderConfiguration,
} from "agora-rtc-sdk-ng";
import type { ClientMessage } from "../../shared/protocol";
import { browserDebugEnabled, browserDiagnosticsLevel, debugError, debugEvent } from "../lib/debug";
import { debugRtcReport } from "../lib/debug-webrtc";
import type { HostPublisherTransport, PublisherUploadObserver } from "../media/host-sfu-route";
import { MIN_VIDEO_BITRATE, screenAudioBitrate, type QualityProfile, type QualityResolution } from "../media/quality";
import type { SfuConnectionConfig, SfuPublisherFailureStage } from "../sfu/publisher";
import { EMPTY_METRICS, type ConnectionMetrics } from "../types";
import { AgoraSession, agoraParameter, type AgoraSessionOptions } from "./client";

// A pause this long withdraws the picture from Agora, so Viewers stop paying
// for a video subscription. The server meter applies the same delay
// (agora.pausedPictureRelease); resume publishes the same tracks again.
export const AGORA_PAUSE_UNPUBLISH_MS = 3 * 60_000;

interface AgoraPublisherEvents {
  send: (message: ClientMessage) => boolean;
  onDisconnected: () => void;
  onStats?: (metrics: ConnectionMetrics) => void;
  onUploadState?: PublisherUploadObserver;
}

const OPTIMIZATION_MODE = {
  "maintain-resolution": "detail",
  balanced: "balanced",
  "maintain-framerate": "motion",
} as const satisfies Record<
  QualityProfile["degradationPreference"],
  Parameters<ILocalVideoTrack["setOptimizationMode"]>[0]
>;

function fitResolution(source: QualityResolution, ceiling: QualityResolution): QualityResolution {
  const scale = Math.min(1, ceiling.width / source.width, ceiling.height / source.height);
  return {
    width: Math.max(1, Math.floor(source.width * scale)),
    height: Math.max(1, Math.floor(source.height * scale)),
  };
}

export function clampAgoraProfile(profile: QualityProfile): QualityProfile {
  return { ...profile, resolution: fitResolution(profile.resolution, { width: 1920, height: 1080 }) };
}

// Size and frame rate stay out of the SDK's encoder configuration: it applies
// them as track constraints, which a received track such as the App's native
// preview rejects. capSender enforces both on the RTCRtpSender instead.
function encoderConfig(profile: QualityProfile, cap: number | null): VideoEncoderConfiguration {
  const maxBitrate = Math.min(profile.maxBitrate, cap ?? Infinity);
  const maxKbps = cap === null ? Math.round(maxBitrate / 1000) : Math.floor(maxBitrate / 1000);
  return {
    bitrateMin: Math.min(MIN_VIDEO_BITRATE / 1000, maxKbps),
    bitrateMax: maxKbps,
  };
}

function videoResolution(track: MediaStreamTrack, profile: QualityProfile): QualityResolution {
  const { width, height } = track.getSettings();
  return width && height ? fitResolution({ width, height }, profile.resolution) : profile.resolution;
}

interface AgoraGatewayVideoCodec {
  rtpMap?: { encodingName: string };
  fmtp?: { parameters?: { "profile-level-id"?: string; "packetization-mode"?: string } };
  rtcpFeedbacks?: Array<{ type: string; parameter?: string }>;
}

function agoraServerVideoCapabilities(client: IAgoraRTCClient | null): {
  serverH264Profiles: string[] | null;
  serverVideoFeedbacks: string[] | null;
} {
  const unavailable = { serverH264Profiles: null, serverVideoFeedbacks: null };
  try {
    // SDK 4.24.10's live client keeps the recv list used by Mee() on Ane.
    // Reading the backing field avoids the rtpCapabilities getter's deep copy.
    const live = client as {
      _p2pChannel?: { connection?: { remoteSDP?: {
        _rtpCapabilities?: { recv?: { videoCodecs?: AgoraGatewayVideoCodec[] } };
      } } };
    } | null;
    const codecs = live?._p2pChannel?.connection?.remoteSDP?._rtpCapabilities?.recv?.videoCodecs;
    if (!Array.isArray(codecs)) return unavailable;
    const profiles = new Set<string>();
    const feedbacks = new Set<string>();
    for (const codec of codecs) {
      if (codec?.rtpMap?.encodingName.toLowerCase() !== "h264") continue;
      const parameters = codec.fmtp?.parameters;
      const profile = parameters?.["profile-level-id"]?.toLowerCase();
      const mode = parameters?.["packetization-mode"];
      profiles.add(profile && mode !== undefined && mode !== "1" ? `${profile};pm=${mode}` : profile ?? "unknown");
      for (const { type, parameter } of codec.rtcpFeedbacks ?? []) {
        if (type) feedbacks.add((parameter ? `${type} ${parameter}` : type).toLowerCase());
      }
    }
    return { serverH264Profiles: [...profiles], serverVideoFeedbacks: [...feedbacks] };
  } catch {
    return unavailable;
  }
}

export class AgoraPublisher implements HostPublisherTransport {
  private readonly session: AgoraSession;
  private config: Pick<SfuConnectionConfig, "connectionId" | "publicationGeneration" | "revision"> | null = null;
  private video: { local: ILocalVideoTrack; source: MediaStreamTrack; track: MediaStreamTrack } | null = null;
  private audio: { local: ILocalAudioTrack; source: MediaStreamTrack; track: MediaStreamTrack; bitrate: number } | null = null;
  private profile: QualityProfile | null = null;
  private resolution: QualityResolution | null = null;
  private paused = false;
  private withdrawn = false;
  private uploadLimit: number | null = null;
  private pauseTimer: ReturnType<typeof setTimeout> | null = null;
  private closed = false;
  private failureStage: SfuPublisherFailureStage | null = null;
  private statsTimer: ReturnType<typeof setInterval> | null = null;
  private operation = Promise.resolve(true);

  constructor(
    private readonly events: AgoraPublisherEvents,
    options?: Pick<AgoraSessionOptions, "loadSdk" | "reconnectGraceMs">,
  ) {
    this.session = new AgoraSession("host", {
      ...options,
      onRefreshRequired: revision => events.send({ type: "refresh-sfu", revision }),
      onFailure: () => this.fail("transport"),
    });
  }

  async connect(config: SfuConnectionConfig): Promise<boolean> {
    this.updateConfig(config);
    const connected = await this.session.connect(config);
    if (!connected) this.failureStage ??= "connect";
    return connected;
  }

  updateConfig(config: SfuConnectionConfig): void {
    const { connectionId, publicationGeneration, revision } = config;
    this.config = { connectionId, publicationGeneration, revision };
    this.session.updateConfig(config);
  }

  async acceptSignal(): Promise<void> {}

  async activate(stream: MediaStream | null, requested: QualityProfile): Promise<boolean> {
    const source = stream?.getVideoTracks()[0];
    const { client, sdk } = this.session;
    if (this.closed || !client || !sdk || !source || source.readyState !== "live") {
      this.failureStage ??= "source";
      return false;
    }
    const profile = clampAgoraProfile(requested);
    const resolution = videoResolution(source, profile);
    const track = source.clone();
    track.enabled = !this.paused;
    try {
      const cap = this.uploadLimit;
      const local = sdk.createCustomVideoTrack({
        mediaStreamTrack: track,
        ...encoderConfig(profile, cap),
        optimizationMode: OPTIMIZATION_MODE[profile.degradationPreference],
      });
      this.video = { local, track, source };
      const audio = this.createAudio(stream!.getAudioTracks()[0], profile);
      if (this.events.onUploadState) await this.reportUploadState(1);
      if (this.closed) return false;
      if (cap !== this.uploadLimit) await local.setEncoderConfiguration(encoderConfig(profile, this.uploadLimit));
      if (this.closed) return false;
      await client.publish(audio ? [local, audio] : [local]);
      if (this.closed) return false;
      this.profile = profile;
      this.resolution = resolution;
      await this.capSender();
      if (!this.sendMedia()) throw new Error("SFU signaling is unavailable");
      this.statsTimer = setInterval(() => this.reportStats(), 2_000);
      return true;
    } catch {
      if (!this.video) track.stop();
      this.failureStage ??= "video-publish";
      return false;
    }
  }

  replaceStream(stream: MediaStream | null): Promise<boolean> {
    return this.queue(async () => {
      const { client } = this.session;
      const { video, profile, resolution } = this;
      const source = stream?.getVideoTracks()[0];
      if (!client || !video || !profile || !resolution || !source || source.readyState !== "live") return false;
      if (source !== video.source) {
        const track = source.clone();
        track.enabled = !this.paused;
        try {
          await video.local.replaceTrack(track, true);
          if (this.closed) return false;
          this.video = { local: video.local, source, track };
          track.enabled = !this.paused;
        } finally {
          if (this.video?.track !== track) track.stop();
        }
      }
      const nextResolution = videoResolution(source, profile);
      const resized = nextResolution.width !== resolution.width || nextResolution.height !== resolution.height;
      this.resolution = nextResolution;
      await this.capSender();
      const previousAudio = this.audio;
      const nextAudio = stream!.getAudioTracks()[0];
      if (nextAudio !== previousAudio?.source) {
        if (previousAudio) {
          if (!this.withdrawn) await client.unpublish(previousAudio.local);
          if (this.closed) return false;
          previousAudio.local.close();
          this.audio = null;
        }
        if (this.closed) return false;
        const audio = this.createAudio(nextAudio, profile);
        if (this.events.onUploadState) await this.reportUploadState(this.withdrawn ? 0 : 1);
        if (this.closed) return false;
        if (audio && !this.withdrawn) await client.publish(audio);
      }
      return !this.closed && (!(resized || !!previousAudio !== !!this.audio) || this.sendMedia());
    }, "transport");
  }

  updateProfile(requested: QualityProfile): Promise<boolean> {
    return this.queue(async () => {
      const video = this.video;
      if (!video) return false;
      const profile = clampAgoraProfile(requested);
      const resolution = videoResolution(video.source, profile);
      await video.local.setEncoderConfiguration(encoderConfig(profile, this.uploadLimit));
      if (this.closed) return false;
      try {
        await video.local.setOptimizationMode(OPTIMIZATION_MODE[profile.degradationPreference]);
      } catch {
        // Some browsers cannot apply Agora's optimization mode.
      }
      if (this.closed) return false;
      this.profile = profile;
      this.resolution = resolution;
      await this.capSender();
      return this.sendMedia();
    }, "sender-config");
  }

  setUploadLimit(cap: number | null): void {
    if (this.uploadLimit === cap) return;
    this.uploadLimit = cap;
    if (!this.profile) return;
    void this.queue(async () => {
      const { video, profile } = this;
      if (!video || !profile) return false;
      try {
        await video.local.setEncoderConfiguration(encoderConfig(profile, this.uploadLimit));
        if (this.closed) return false;
        if (!this.withdrawn) await this.capSender();
        return !this.closed;
      } catch {
        if (!this.closed) this.fail("sender-config");
        return false;
      }
    }, "sender-config");
  }

  setPaused(paused: boolean): void {
    this.paused = paused;
    if (this.video) this.video.track.enabled = !paused;
    if (this.audio) this.audio.track.enabled = !paused;
    if (!paused) {
      this.clearPauseTimer();
      if (this.withdrawn) void this.queue(() => this.restorePublication(), "video-publish");
    } else if (this.pauseTimer === null && !this.withdrawn) {
      this.pauseTimer = setTimeout(() => {
        this.pauseTimer = null;
        void this.queue(() => this.withdrawPublication(), "video-publish");
      }, AGORA_PAUSE_UNPUBLISH_MS);
    }
  }

  getFailureStage(): SfuPublisherFailureStage | null { return this.failureStage; }

  async deactivate(): Promise<boolean> {
    await this.disconnect();
    return true;
  }

  disconnect(): Promise<void> {
    this.closed = true;
    this.clearPauseTimer();
    if (this.statsTimer !== null) clearInterval(this.statsTimer);
    this.statsTimer = null;
    const video = this.video;
    const audio = this.audio;
    this.video = this.audio = null;
    const closing = this.session.disconnect();
    video?.local.close();
    audio?.local.close();
    return closing;
  }

  // Scale the encoded picture to the signaled resolution (never above 1080p)
  // and cap its frame rate. Each stats tick repeats this, so a changed source
  // size or a sender the SDK recreated after reconnecting is corrected.
  private async capSender(): Promise<void> {
    const { video, profile, resolution } = this;
    const sender = video?.local.getRTCRtpTransceiver()?.sender;
    if (!video || !profile || !resolution || !sender) return;
    const { width, height } = video.source.getSettings();
    const scaleResolutionDownBy = width && height
      ? Math.max(1, width / resolution.width, height / resolution.height)
      : 1;
    const parameters = sender.getParameters();
    const encoding = parameters.encodings?.[0];
    const cap = this.uploadLimit === null ? undefined : Math.min(profile.maxBitrate, this.uploadLimit);
    const maxBitrate = cap === undefined ? encoding?.maxBitrate : Math.min(encoding?.maxBitrate ?? cap, cap);
    if (!encoding || encoding.scaleResolutionDownBy === scaleResolutionDownBy &&
      encoding.maxFramerate === profile.maxFramerate && encoding.maxBitrate === maxBitrate) return;
    encoding.scaleResolutionDownBy = scaleResolutionDownBy;
    encoding.maxFramerate = profile.maxFramerate;
    if (cap !== undefined) encoding.maxBitrate = maxBitrate;
    await sender.setParameters(parameters);
  }

  // Leave the tracks and the channel in place; only the publication goes.
  private async withdrawPublication(): Promise<boolean> {
    const { client } = this.session;
    if (!this.paused || this.withdrawn || !client || !this.video) return true;
    try {
      await client.unpublish(this.publishedTracks());
    } catch {
      // The picture stays published; a broken channel fails through the session.
      return true;
    }
    if (this.closed) return false;
    this.withdrawn = true;
    if (this.events.onUploadState) await this.reportUploadState(0);
    if (!this.paused && !this.closed) return this.restorePublication();
    return true;
  }

  // Viewers would otherwise stay without a picture after resume.
  private async restorePublication(): Promise<boolean> {
    const { client } = this.session;
    const { video, profile } = this;
    if (this.paused || !this.withdrawn || !client || !video || !profile) return true;
    try {
      if (this.events.onUploadState) await this.reportUploadState(1);
      if (this.closed) return false;
      if (this.uploadLimit !== null || this.events.onUploadState) {
        await video.local.setEncoderConfiguration(encoderConfig(profile, this.uploadLimit));
        if (this.closed) return false;
        await this.capSender();
      }
      if (this.closed) return false;
      if (this.paused) {
        if (this.events.onUploadState) await this.reportUploadState(0);
        return true;
      }
      await client.publish(this.publishedTracks());
      if (this.closed) return false;
      this.withdrawn = false;
      if (this.uploadLimit !== null) await this.capSender();
    } catch {
      this.fail("video-publish");
      return false;
    }
    return true;
  }

  private reportUploadState(activeCount: number): void | Promise<void> {
    return this.events.onUploadState?.({ activeCount, hasShareAudio: this.audio !== null });
  }

  private publishedTracks(): Array<ILocalVideoTrack | ILocalAudioTrack> {
    return [this.video!.local, ...(this.audio ? [this.audio.local] : [])];
  }

  private clearPauseTimer(): void {
    if (this.pauseTimer !== null) clearTimeout(this.pauseTimer);
    this.pauseTimer = null;
  }

  private queue(work: () => Promise<boolean>, stage: SfuPublisherFailureStage): Promise<boolean> {
    this.operation = this.operation.then(() => this.closed ? false : work()).catch(() => {
      this.failureStage = stage;
      return false;
    });
    return this.operation;
  }

  private createAudio(source: MediaStreamTrack | undefined, profile: QualityProfile): ILocalAudioTrack | null {
    if (!source) return null;
    const track = source.clone();
    track.enabled = !this.paused;
    const bitrate = Math.round(screenAudioBitrate(profile.maxAudioBitrate) / 1000);
    try {
      const local = this.session.sdk!.createCustomAudioTrack({
        mediaStreamTrack: track,
        encoderConfig: { bitrate, stereo: true },
      });
      this.audio = { local, source, track, bitrate };
      return local;
    } catch (error) {
      track.stop();
      this.failureStage = "audio-publish";
      throw error;
    }
  }

  private sendMedia(): boolean {
    const codec = this.session.agora?.codec;
    if (!this.config || !codec || !this.profile || !this.resolution) return false;
    return this.events.send({
      ...this.config,
      type: "sfu-signal",
      kind: "media",
      media: {
        codec,
        layers: [{ rid: "", ...this.resolution, bitrate: this.profile.maxBitrate }],
        audio: !!this.audio,
        audioBitrate: this.audio ? this.audio.bitrate * 1000 : 0,
      },
    });
  }

  private fail(stage: SfuPublisherFailureStage): void {
    if (this.closed) return;
    this.failureStage = stage;
    void this.disconnect();
    this.events.onDisconnected();
  }

  private reportStats(): void {
    if (!this.closed && !this.withdrawn) {
      // A transient failure is retried on the next tick.
      void this.capSender().catch(() => undefined);
    }
    const stats = this.session.client?.getLocalVideoStats();
    if (browserDiagnosticsLevel !== "off") void this.debugSender(stats);
    if (!stats || !this.events.onStats) return;
    const { sendResolutionWidth: width, sendResolutionHeight: height } = stats;
    this.events.onStats({
      ...EMPTY_METRICS,
      sampleTimestampMs: performance.now(),
      frameWidth: width || null,
      frameHeight: height || null,
      resolution: width && height ? `${width}x${height}` : null,
      framesPerSecond: stats.sendFrameRate ?? null,
      bitrateKbps: stats.sendBitrate / 1000,
      packetsLost: stats.sendPacketsLost ?? null,
      packetLossPercent: stats.currentPacketLossRate * 100,
      jitterMs: stats.sendJitterMs ?? null,
      rttMs: stats.sendRttMs ?? null,
      captureWidth: stats.captureResolutionWidth || null,
      captureHeight: stats.captureResolutionHeight || null,
      captureFramesPerSecond: stats.captureFrameRate ?? null,
      codec: stats.codecType ? `video/${stats.codecType}` : null,
    });
  }

  // Forced relay sends no sender quality evidence, so Debug records the uplink
  // directly. The sender cap already includes any limit Agora's servers push.
  private async debugSender(stats: LocalVideoTrackStats | undefined): Promise<void> {
    const { video, config, profile } = this;
    if (!video || !config) return;
    const identity = {
      connectionId: config.connectionId,
      publicationGeneration: config.publicationGeneration,
      role: "agora-send",
    };
    if (!browserDebugEnabled) {
      // Support keeps the existing sender sample without an extra getStats call.
      debugEvent("agora", "sender", {
        ...identity,
        requestedBitrate: profile?.maxBitrate ?? null,
        targetSendBitrate: stats?.targetSendBitrate ?? null,
        sendBitrate: stats?.sendBitrate ?? null,
        sendFrameRate: stats?.sendFrameRate ?? null,
        sendResolution: stats ? `${stats.sendResolutionWidth}x${stats.sendResolutionHeight}` : null,
        codecType: stats?.codecType ?? null,
      });
      return;
    }
    const sender = video.local.getRTCRtpTransceiver()?.sender;
    if (!sender) return;
    try {
      // The SDK keeps the server-pushed limit (Kbps) on this undocumented field.
      const limit = (video.local as { _forceBitrateLimit?: { max_bitrate?: number } })._forceBitrateLimit;
      const sdk = this.session.sdk;
      debugEvent("agora", "sender", {
        ...identity,
        requestedBitrate: profile?.maxBitrate ?? null,
        encodingMaxBitrate: sender.getParameters().encodings?.[0]?.maxBitrate ?? null,
        serverMaxKbps: limit?.max_bitrate ?? null,
        targetSendBitrate: stats?.targetSendBitrate ?? null,
        sendBitrate: stats?.sendBitrate ?? null,
        sendFrameRate: stats?.sendFrameRate ?? null,
        captureFrameRate: stats?.captureFrameRate ?? null,
        encodeDelay: stats?.encodeDelay ?? null,
        sendResolution: stats ? `${stats.sendResolutionWidth}x${stats.sendResolutionHeight}` : null,
        codecType: stats?.codecType ?? null,
        h264Profile: sdk ? agoraParameter(sdk, "H264_PROFILE_LEVEL_ID") : null,
        h264FirstProfile: sdk ? agoraParameter(sdk, "FIRST_H264_PROFILE_LEVEL_ID") : null,
        ...agoraServerVideoCapabilities(this.session.client),
        encodedTransform: sdk ? agoraParameter(sdk, "ENABLE_ENCODED_TRANSFORM") : null,
      });
      debugRtcReport(identity, await sender.getStats());
    } catch (error) {
      debugError("webrtc", "collector-failed", error, { ...identity, collector: "getStats" });
    }
  }
}
