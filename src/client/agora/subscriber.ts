import type { IAgoraRTCRemoteUser, IRemoteAudioTrack, IRemoteVideoTrack } from "agora-rtc-sdk-ng";
import type { ClientMessage } from "../../shared/protocol";
import { observeDecodedFrameProof } from "../media/decoded-frame-proof";
import type { ViewerSubscriberTransport } from "../media/viewer-sfu-route";
import type { SfuConnectionConfig } from "../sfu/peer";
import { EMPTY_METRICS, type ConnectionMetrics } from "../types";
import { decodedVideoFrameSamples } from "../webrtc/stats";
import { AgoraSession, type AgoraSessionOptions } from "./client";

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
  private proofMode: "fresh" | "progress" | null = null;
  private stopProof: (() => void) | null = null;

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
    this.statsTimer = setInterval(() => this.reportStats(), 2_000);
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
      client?.off("user-published", this.onPublished);
      client?.off("user-unpublished", this.onUnpublished);
      client?.off("user-left", this.onLeft);
      if (this.statsTimer !== null) clearInterval(this.statsTimer);
      this.statsTimer = null;
      this.stopDecodedFrameProof();
      this.clearTracks();
      this.events.onStream(null);
    }
    return this.session.disconnect();
  }

  private publisher(): IAgoraRTCRemoteUser | undefined {
    return this.session.client?.remoteUsers.find(user => user.uid === this.session.agora?.publisherUid);
  }

  private readonly onPublished = (user: IAgoraRTCRemoteUser, kind: string): void => {
    if (user.uid === this.session.agora?.publisherUid && (kind === "video" || kind === "audio")) {
      this.queueSubscription(() => this.syncTracks());
    }
  };

  private readonly onUnpublished = (user: IAgoraRTCRemoteUser, kind: string): void => {
    if (user.uid !== this.session.agora?.publisherUid) return;
    if (kind === "video") this.setVideo(null);
    else if (kind === "audio") {
      this.audio = null;
      this.emitStream();
    }
  };

  private readonly onLeft = (user: IAgoraRTCRemoteUser): void => {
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
      const video = await client.subscribe(publisher, "video");
      if (!this.closed && this.publisher() === publisher && publisher.hasVideo) this.setVideo(video);
    }
    if (!this.closed && this.publisher() === publisher && publisher.hasAudio && !this.audio) {
      const audio = await client.subscribe(publisher, "audio");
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
    this.events.onVideoAvailability(!!video);
    this.emitStream();
    this.startProof();
  }

  private readonly onTransceiver = (transceiver: RTCRtpTransceiver): void => {
    this.receiver = transceiver.receiver;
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
        return true;
      },
    });
  }

  private fail(): void {
    if (this.closed) return;
    void this.disconnect();
    this.events.onDisconnected();
  }

  private reportStats(): void {
    const { client, agora } = this.session;
    if (!client || !agora || !this.video) return;
    const video = client.getRemoteVideoStats()[agora.publisherUid];
    if (!video) return;
    const audio = this.audio ? client.getRemoteAudioStats()[agora.publisherUid] : undefined;
    const { receiveResolutionWidth: width, receiveResolutionHeight: height } = video;
    this.events.onStats({
      ...EMPTY_METRICS,
      sampleTimestampMs: performance.now(),
      frameWidth: width || null,
      frameHeight: height || null,
      resolution: width && height ? `${width}x${height}` : null,
      framesPerSecond: video.decodeFrameRate ?? video.receiveFrameRate ?? null,
      bitrateKbps: video.receiveBitrate / 1000,
      packetsLost: video.receivePacketsLost ?? null,
      packetLossPercent: video.currentPacketLossRate * 100,
      endToEndDelayMs: video.end2EndDelay,
      freezePercent: video.freezeRate * 100,
      codec: `video/${video.codecType ?? agora.codec.toUpperCase()}`,
      audioBitrateKbps: audio ? audio.receiveBitrate / 1000 : null,
      audioPacketLossPercent: audio ? audio.currentPacketLossRate * 100 : null,
      audioCodec: audio?.codecType ? `audio/${audio.codecType}` : null,
    });
  }
}
