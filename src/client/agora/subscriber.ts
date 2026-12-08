import type { IAgoraRTCRemoteUser, IRemoteAudioTrack, IRemoteVideoTrack } from "agora-rtc-sdk-ng";
import type { ClientMessage } from "../../shared/protocol";
import { browserDebugEnabled, debugEvent } from "../lib/debug";
import { observeDecodedFrameProof } from "../media/decoded-frame-proof";
import type { ViewerSubscriberTransport } from "../media/viewer-sfu-route";
import type { SfuConnectionConfig } from "../sfu/peer";
import type { ConnectionMetrics } from "../types";
import {
  collectConnectionMetricsFromReport,
  createStatsAccumulator,
  decodedVideoFrameSamples,
  type StatsAccumulator,
} from "../webrtc/stats";
import { AgoraSession, type AgoraSessionOptions } from "./client";

// Debug samples while the first picture is pending; the route owner's
// deadline ends every attempt well inside this bound.
const FIRST_FRAME_WAIT_INTERVAL_MS = 2_000;
const FIRST_FRAME_WAIT_SAMPLES = 15;
const INBOUND_VIDEO_COUNTERS = [
  "bytesReceived", "packetsReceived", "packetsLost", "framesReceived", "framesDecoded",
  "keyFramesDecoded", "pliCount", "nackCount", "firCount",
] as const;

function inboundVideoCounters(report: RTCStatsReport): Record<string, number> {
  const counters: Record<string, number> = {};
  report.forEach(stat => {
    const record = stat as Record<string, unknown>;
    if (record.type !== "inbound-rtp" || record.kind !== "video") return;
    for (const key of INBOUND_VIDEO_COUNTERS) {
      const value = record[key];
      if (typeof value === "number" && Number.isFinite(value)) counters[key] = (counters[key] ?? 0) + value;
    }
  });
  return counters;
}

function agoraErrorCode(error: unknown): string {
  const code = (error as { code?: unknown } | null)?.code;
  return typeof code === "string" || typeof code === "number" ? String(code) : "unknown";
}

interface AgoraSubscriberEvents {
  send: (message: ClientMessage) => boolean;
  onStream: (stream: MediaStream | null) => void;
  onVideoAvailability: (available: boolean) => void;
  onStats: (metrics: ConnectionMetrics) => void;
  onFirstDecodedFrame: () => boolean;
  onState: (state: "connected" | "reconnecting") => void;
  onDisconnected: () => void;
}

export class AgoraSubscriber implements ViewerSubscriberTransport {
  private readonly session: AgoraSession;
  private readonly stream = new MediaStream();
  private video: IRemoteVideoTrack | null = null;
  private audio: IRemoteAudioTrack | null = null;
  private receiver: RTCRtpReceiver | null = null;
  private active = false;
  private closed = false;
  private reconnecting = false;
  private subscription = Promise.resolve();
  private statsTimer: ReturnType<typeof setInterval> | null = null;
  private statsReceiver: RTCRtpReceiver | null = null;
  private statsAccumulator: StatsAccumulator = createStatsAccumulator();
  private statsPending = false;
  private proofMode: "fresh" | "progress" | null = null;
  private stopProof: (() => void) | null = null;
  private waitTimer: ReturnType<typeof setInterval> | null = null;
  private waitStartedAt = 0;
  private waitSamples = 0;
  private waitPending = false;

  constructor(
    private readonly events: AgoraSubscriberEvents,
    options?: Pick<AgoraSessionOptions, "loadSdk" | "reconnectGraceMs">,
  ) {
    this.session = new AgoraSession("audience", {
      ...options,
      onRefreshRequired: revision => events.send({ type: "refresh-sfu", revision }),
      onFailure: () => this.fail(),
      onState: state => {
        if (this.reconnecting) return;
        events.onState(state);
        if (state === "connected") this.queueSubscription(() => this.syncTracks());
      },
    });
  }

  async connect(config: SfuConnectionConfig): Promise<boolean> {
    if (!(await this.session.connect(config))) return false;
    const client = this.session.client;
    if (!client) return false;
    client.on("user-joined", this.onJoined);
    client.on("user-published", this.onPublished);
    client.on("user-unpublished", this.onUnpublished);
    client.on("user-left", this.onLeft);
    return true;
  }

  updateConfig(config: SfuConnectionConfig): void { this.session.updateConfig(config); }
  getRemoteInput(): null { return null; }
  isConnected(): boolean {
    return !this.reconnecting && this.session.client?.connectionState === "CONNECTED";
  }
  async acceptSignal(): Promise<void> {}
  resync(): void {}

  activate(): boolean {
    if (!this.session.client || this.closed) return false;
    if (this.active) return true;
    this.active = true;
    this.statsTimer = setInterval(() => void this.reportStats(), 2_000);
    const publisher = this.publisher();
    debugEvent("agora", "subscriber-activated", {
      connectionState: this.session.client.connectionState, remoteUsers: this.session.client.remoteUsers.length,
      publisher: !!publisher, hasVideo: publisher?.hasVideo ?? false, hasAudio: publisher?.hasAudio ?? false,
    });
    this.startFirstFrameWait();
    this.queueSubscription(() => this.syncTracks());
    return true;
  }

  deactivate(): boolean {
    void this.disconnect();
    return true;
  }

  reconnect(): boolean {
    if (!this.active || this.closed || this.reconnecting) return false;
    this.reconnecting = true;
    this.events.onState("reconnecting");
    this.queueSubscription(async () => {
      const client = this.session.client;
      if (!client) return;
      const publisher = this.publisher();
      const video = this.video;
      const audio = this.audio;
      this.clearTracks();
      if (client.connectionState === "CONNECTED" && publisher) {
        if (video && publisher.hasVideo) await client.unsubscribe(publisher, "video");
        if (audio && publisher.hasAudio) await client.unsubscribe(publisher, "audio");
      } else if (!(await this.session.rejoin())) {
        this.fail();
        return;
      }
      if (this.closed) return;
      this.reconnecting = false;
      await this.syncTracks();
      if (!this.closed) this.events.onState("connected");
    });
    return true;
  }

  armDecodedFrameProof(requireProgress = false): void {
    this.proofMode = requireProgress ? "progress" : "fresh";
    this.startProof();
  }

  stopDecodedFrameProof(): void {
    this.proofMode = null;
    this.stopProof?.();
    this.stopProof = null;
  }

  disconnect(): Promise<void> {
    if (!this.closed) {
      this.closed = true;
      this.active = false;
      const client = this.session.client;
      client?.off("user-joined", this.onJoined);
      client?.off("user-published", this.onPublished);
      client?.off("user-unpublished", this.onUnpublished);
      client?.off("user-left", this.onLeft);
      if (this.statsTimer !== null) clearInterval(this.statsTimer);
      this.statsTimer = null;
      this.stopFirstFrameWait();
      this.stopDecodedFrameProof();
      this.clearTracks();
      this.events.onStream(null);
    }
    return this.session.disconnect();
  }

  private publisher(): IAgoraRTCRemoteUser | undefined {
    return this.session.client?.remoteUsers.find(user => user.uid === this.session.agora?.publisherUid);
  }

  // Debug records whether a user is the publisher; uids stay out of reports.
  private debugUser(event: string, user: IAgoraRTCRemoteUser, kind?: string): void {
    debugEvent("agora", event, {
      ...(kind === undefined ? {} : { kind }),
      publisher: user.uid === this.session.agora?.publisherUid, hasVideo: user.hasVideo, hasAudio: user.hasAudio,
    });
  }

  private readonly onJoined = (user: IAgoraRTCRemoteUser): void => this.debugUser("user-joined", user);

  private readonly onPublished = (user: IAgoraRTCRemoteUser, kind: string): void => {
    this.debugUser("user-published", user, kind);
    if (user.uid === this.session.agora?.publisherUid && (kind === "video" || kind === "audio")) {
      this.queueSubscription(() => this.syncTracks());
    }
  };

  private readonly onUnpublished = (user: IAgoraRTCRemoteUser, kind: string): void => {
    this.debugUser("user-unpublished", user, kind);
    if (user.uid !== this.session.agora?.publisherUid) return;
    if (kind === "video") this.setVideo(null);
    else if (kind === "audio") {
      this.audio = null;
      this.emitStream();
    }
  };

  private readonly onLeft = (user: IAgoraRTCRemoteUser): void => {
    this.debugUser("user-left", user);
    if (user.uid === this.session.agora?.publisherUid) this.clearTracks();
  };

  private queueSubscription(work: () => Promise<void>): void {
    this.subscription = this.subscription.then(async () => {
      if (this.active && !this.closed) await work();
    }).catch(() => this.fail());
  }

  private async syncTracks(): Promise<void> {
    const client = this.session.client;
    const publisher = this.publisher();
    if (!client || !publisher || !this.isConnected()) return;
    if (publisher.hasVideo && !this.video) {
      const video = await this.traceSubscribe("video", () => client.subscribe(publisher, "video"));
      if (!this.closed && this.publisher() === publisher && publisher.hasVideo) this.setVideo(video);
    }
    if (!this.closed && this.publisher() === publisher && publisher.hasAudio && !this.audio) {
      const audio = await this.traceSubscribe("audio", () => client.subscribe(publisher, "audio"));
      if (!this.closed && this.publisher() === publisher && publisher.hasAudio) {
        this.audio = audio;
        this.emitStream();
      }
    }
  }

  private clearTracks(): void {
    this.audio = null;
    this.setVideo(null);
  }

  private setVideo(video: IRemoteVideoTrack | null): void {
    if (this.video === video) return;
    this.video?.off("transceiver-updated", this.onTransceiver);
    this.video = video;
    video?.on("transceiver-updated", this.onTransceiver);
    this.receiver = video?.getRTCRtpTransceiver()?.receiver ?? null;
    debugEvent("agora", "video-track", { video: !!video, receiver: !!this.receiver });
    this.events.onVideoAvailability(!!video);
    this.emitStream();
    this.startProof();
  }

  private readonly onTransceiver = (transceiver: RTCRtpTransceiver): void => {
    this.receiver = transceiver.receiver;
    debugEvent("agora", "transceiver-updated", { receiver: !!this.receiver });
    this.emitStream();
    this.startProof();
  };

  private emitStream(): void {
    const tracks = [this.video?.getMediaStreamTrack(), this.audio?.getMediaStreamTrack()];
    for (const track of this.stream.getTracks()) {
      if (!tracks.includes(track)) this.stream.removeTrack(track);
    }
    for (const track of tracks) {
      if (track && !this.stream.getTracks().includes(track)) this.stream.addTrack(track);
    }
    if (this.active && this.video) this.events.onStream(this.stream);
  }

  private startProof(): void {
    this.stopProof?.();
    this.stopProof = null;
    const { receiver, proofMode: mode } = this;
    if (!this.active || !receiver || !mode) return;
    this.stopProof = observeDecodedFrameProof({
      readFramesDecoded: async () => decodedVideoFrameSamples(await receiver.getStats()),
      owns: () => this.active && this.receiver === receiver && this.proofMode === mode,
      requireProgress: mode === "progress",
      onProof: () => {
        if (!this.isConnected() || !this.events.onFirstDecodedFrame()) return false;
        this.stopDecodedFrameProof();
        if (this.waitTimer !== null) {
          debugEvent("agora", "first-frame-proven", { elapsedMs: Date.now() - this.waitStartedAt });
          this.stopFirstFrameWait();
        }
        return true;
      },
    });
  }

  private async traceSubscribe<T>(kind: "video" | "audio", subscribe: () => Promise<T>): Promise<T> {
    debugEvent("agora", "subscribe-started", { kind });
    try {
      const track = await subscribe();
      debugEvent("agora", "subscribe-completed", { kind });
      return track;
    } catch (error) {
      debugEvent("agora", "subscribe-failed", { kind, code: agoraErrorCode(error) });
      throw error;
    }
  }

  // Debug-only evidence for a pending first picture: whether the publisher's
  // video was announced and subscribed, and what its receiver actually got.
  private startFirstFrameWait(): void {
    if (!browserDebugEnabled || this.waitTimer !== null) return;
    this.waitStartedAt = Date.now();
    this.waitSamples = 0;
    this.waitTimer = setInterval(() => void this.sampleFirstFrameWait(), FIRST_FRAME_WAIT_INTERVAL_MS);
  }

  private stopFirstFrameWait(): void {
    if (this.waitTimer !== null) clearInterval(this.waitTimer);
    this.waitTimer = null;
  }

  private async sampleFirstFrameWait(): Promise<void> {
    if (this.closed || this.waitSamples >= FIRST_FRAME_WAIT_SAMPLES) {
      this.stopFirstFrameWait();
      return;
    }
    if (this.waitPending) return;
    this.waitSamples += 1;
    this.waitPending = true;
    try {
      const { client, agora } = this.session;
      const publisher = this.publisher();
      const video = agora ? client?.getRemoteVideoStats()[agora.publisherUid] : undefined;
      const audio = agora ? client?.getRemoteAudioStats()[agora.publisherUid] : undefined;
      const receiver = this.receiver;
      const counters = receiver ? inboundVideoCounters(await receiver.getStats()) : {};
      if (this.waitTimer === null) return;
      debugEvent("agora", "first-frame-wait", {
        elapsedMs: Date.now() - this.waitStartedAt,
        connectionState: client?.connectionState ?? null,
        publisher: !!publisher, hasVideo: publisher?.hasVideo ?? false, hasAudio: publisher?.hasAudio ?? false,
        videoSubscribed: !!this.video, audioSubscribed: !!this.audio, receiver: !!receiver,
        receiveBitrate: video?.receiveBitrate ?? null, receiveFrameRate: video?.receiveFrameRate ?? null,
        decodeFrameRate: video?.decodeFrameRate ?? null, receivePackets: video?.receivePackets ?? null,
        receivePacketsLost: video?.receivePacketsLost ?? null,
        receiveResolutionWidth: video?.receiveResolutionWidth ?? null,
        receiveResolutionHeight: video?.receiveResolutionHeight ?? null,
        audioReceiveBitrate: audio?.receiveBitrate ?? null, audioReceiveLevel: audio?.receiveLevel ?? null,
        ...counters,
      });
    } catch {
      // Diagnostics never affect the subscription or the route deadline.
    } finally {
      this.waitPending = false;
    }
  }

  private fail(): void {
    if (this.closed) return;
    void this.disconnect();
    this.events.onDisconnected();
  }

  // Quality reports to the Host need the same interval statistics as every
  // other route, so read the WebRTC receivers behind Agora's remote tracks.
  // Agora adds the end-to-end delay and freeze rate only its SDK measures.
  private async reportStats(): Promise<void> {
    const { client, agora } = this.session;
    const receiver = this.receiver;
    if (!client || !agora || !this.video || !receiver || this.statsPending) return;
    if (receiver !== this.statsReceiver) {
      this.statsReceiver = receiver;
      this.statsAccumulator = createStatsAccumulator();
    }
    this.statsPending = true;
    try {
      const audioReceiver = this.audio?.getRTCRtpTransceiver()?.receiver;
      const reports = await Promise.all([receiver.getStats(), audioReceiver?.getStats()]);
      if (this.closed || this.receiver !== receiver) return;
      const merged = new Map<string, unknown>();
      for (const report of reports) report?.forEach((value, id) => merged.set(id, value));
      const metrics = collectConnectionMetricsFromReport(
        merged as unknown as RTCStatsReport, "receive", this.statsAccumulator);
      const video = client.getRemoteVideoStats()[agora.publisherUid];
      this.events.onStats(video ? {
        ...metrics, endToEndDelayMs: video.end2EndDelay, freezePercent: video.freezeRate * 100,
      } : metrics);
    } catch {
      // The next tick samples again.
    } finally {
      this.statsPending = false;
    }
  }
}
