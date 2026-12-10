import type { AgoraConfig, ClientMessage, QualityResolution, SfuMedia } from "../../shared/protocol";
import { AGORA_RECONNECT_GRACE_MS } from "../agora/client";
import { AGORA_PAUSE_UNPUBLISH_MS, clampAgoraProfile } from "../agora/publisher";
import { browserDiagnosticsLevel, debugEvent } from "../lib/debug";
import type { HostPublisherTransport, PublisherUploadObserver } from "../media/host-sfu-route";
import type { QualityProfile } from "../media/quality";
import type { SfuConnectionConfig, SfuPublisherFailureStage } from "../sfu/publisher";
import { EMPTY_METRICS, type ConnectionMetrics } from "../types";
import type { NativeClient } from "./client";
import type { NativeClientEvent, NativeVideoCodec } from "./wire";

const MAX_AGORA_PIXELS = 1920 * 1080;

export function shouldUseNativeAgoraPublisher({
  nativeMode, agora, nativeCodec, agoraPublish, hasShareId, singleOutput, resolution,
}: {
  nativeMode: boolean;
  agora: Pick<AgoraConfig, "codec">;
  nativeCodec: NativeVideoCodec;
  agoraPublish: boolean | undefined;
  hasShareId: boolean;
  singleOutput: boolean;
  resolution: QualityResolution;
}): boolean {
  return nativeMode && agora.codec === "h264" && nativeCodec === "h264" &&
    agoraPublish === true && hasShareId &&
    (!singleOutput || resolution.width * resolution.height <= MAX_AGORA_PIXELS);
}

type AgoraPublicationControl = Pick<NativeClient,
  "prepareAgoraPublication" | "renewAgoraToken" | "updateAgoraPublication" |
  "closeAgoraPublication" | "onEvent" | "onClose"
>;
type NativeAgoraConfig = SfuConnectionConfig & { agora: AgoraConfig };
type AgoraStatsEvent = Extract<NativeClientEvent, { type: "agora-publication-stats" }>;

function fitsAgoraPicture({ width, height }: QualityResolution): boolean {
  return width > 0 && height > 0 && width * height <= MAX_AGORA_PIXELS;
}

export class NativeAgoraPublisher implements HostPublisherTransport {
  private config: NativeAgoraConfig | null = null;
  private unsubscribeEvent: (() => void) | null = null;
  private unsubscribeClose: (() => void) | null = null;
  private prepareAttempted = false;
  private prepared = false;
  private closed = false;
  private closing: Promise<void> | null = null;
  private operation: Promise<unknown> = Promise.resolve();
  private appliedToken: string | null = null;
  private media: SfuMedia | null = null;
  private profile: QualityProfile | null = null;
  private paused = false;
  private pauseExpired = false;
  private withdrawn = false;
  private uploadLimit: number | null = null;
  private pauseTimer: ReturnType<typeof setTimeout> | null = null;
  private reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  private failureStage: SfuPublisherFailureStage | null = null;

  constructor(
    private readonly client: AgoraPublicationControl,
    private readonly shareId: string,
    private readonly events: {
      send: (message: ClientMessage) => boolean;
      onDisconnected: () => void;
      onStats?: (metrics: ConnectionMetrics) => void;
      onUploadState?: PublisherUploadObserver;
    },
    private readonly options: { reconnectGraceMs?: number; pauseUnpublishMs?: number } = {},
  ) {}

  async connect(config: SfuConnectionConfig): Promise<boolean> {
    if (this.closed || this.config || config.agora?.codec !== "h264") return false;
    this.config = { ...config, agora: config.agora };
    this.unsubscribeEvent = this.client.onEvent(event => this.onEvent(event));
    this.unsubscribeClose = this.client.onClose(() => this.fail("transport"));
    return !this.closed;
  }

  updateConfig(next: SfuConnectionConfig): void {
    const current = this.config;
    if (this.closed || !current || next.connectionId !== current.connectionId ||
      next.publicationGeneration !== current.publicationGeneration) return;
    this.config = { ...next, agora: next.agora ?? current.agora };
    if (next.agora && next.agora.token !== current.agora.token && this.prepared) {
      void this.queue(() => this.renewToken()).catch(() => this.fail("transport"));
    }
  }

  async acceptSignal(): Promise<void> {}

  activate(_stream: MediaStream | null, requested: QualityProfile): Promise<boolean> {
    if (this.closed || !this.config || this.prepareAttempted) return Promise.resolve(false);
    this.prepareAttempted = true;
    const activation = this.prepare(this.config, requested);
    this.operation = activation;
    return activation;
  }

  private async prepare(config: NativeAgoraConfig, requested: QualityProfile): Promise<boolean> {
    const pausedAtJoin = this.paused;
    this.appliedToken = config.agora.token;
    try {
      const media = await this.client.prepareAgoraPublication(
        ...this.identity(config), config.agora, requested.maxBitrate, pausedAtJoin,
        ...(this.uploadLimit === null ? [] : [this.uploadLimit] as const),
      );
      if (this.closed) {
        await this.disconnect();
        return false;
      }
      this.prepared = true;
      if (this.events.onUploadState) await this.events.onUploadState({ activeCount: 1, hasShareAudio: media.audio });
      await this.renewToken();
      if (this.closed) return false;
      if (this.paused !== pausedAtJoin || this.pauseExpired) await this.applyPause();
      if (this.closed) return false;
      this.profile = requested;
      if (!this.sendMedia(this.withPictureSize(media, requested))) {
        throw new Error("SFU signaling is unavailable");
      }
      return true;
    } catch {
      if (!this.closed) this.failureStage = "video-publish";
      await this.disconnect();
      return false;
    }
  }

  replaceStream(): Promise<boolean> {
    return Promise.resolve(!this.closed);
  }

  updateProfile(requested: QualityProfile): Promise<boolean> {
    return this.queue(async () => {
      const config = this.config;
      if (!config || !this.prepared) return false;
      const media = await this.client.updateAgoraPublication(...this.identity(config), {
        maxBitrate: requested.maxBitrate,
      });
      if (this.closed) return false;
      this.profile = requested;
      return this.sendMedia(this.withPictureSize(media, requested));
    }).then(updated => updated === true, () => {
      if (!this.closed) this.failureStage = "sender-config";
      return false;
    });
  }

  // Preparation carries the cap. Live changes use the shared source command and send no room media signal.
  setUploadLimit(cap: number | null): void { this.uploadLimit = cap; }

  setPaused(paused: boolean): void {
    if (this.closed || paused === this.paused) return;
    this.paused = paused;
    if (paused) {
      this.pauseTimer = setTimeout(() => {
        this.pauseTimer = null;
        this.pauseExpired = true;
        this.queuePause();
      }, this.options.pauseUnpublishMs ?? AGORA_PAUSE_UNPUBLISH_MS);
    } else {
      this.clearPauseTimer();
      this.pauseExpired = false;
    }
    this.queuePause();
  }

  getFailureStage(): SfuPublisherFailureStage | null {
    return this.failureStage;
  }

  async deactivate(): Promise<boolean> {
    await this.disconnect();
    return true;
  }

  disconnect(): Promise<void> {
    if (this.closing) return this.closing;
    this.closed = true;
    this.clearPauseTimer();
    this.clearReconnectTimer();
    this.unsubscribeEvent?.();
    this.unsubscribeClose?.();
    const config = this.config;
    // The close request cancels an in-flight join as well as retiring a joined publication.
    this.closing = config && this.prepareAttempted
      ? this.client.closeAgoraPublication(...this.identity(config)).catch(() => undefined)
      : Promise.resolve();
    return this.closing;
  }

  private identity(config: SfuConnectionConfig): [string, string, string] {
    return [this.shareId, config.publicationGeneration, config.connectionId];
  }

  private queue<T>(work: () => Promise<T>): Promise<T | undefined> {
    const result = this.operation.then(() => this.closed ? undefined : work());
    this.operation = result.catch(() => undefined);
    return result;
  }

  private async renewToken(): Promise<void> {
    const config = this.config;
    if (!config || config.agora.token === this.appliedToken) return;
    await this.client.renewAgoraToken(...this.identity(config), config.agora.token);
    this.appliedToken = config.agora.token;
  }

  private queuePause(): void {
    if (this.prepared) {
      void this.queue(() => this.applyPause()).catch(() => this.fail("video-publish"));
    }
  }

  private async applyPause(): Promise<void> {
    const config = this.config;
    if (!config) return;
    const paused = this.paused;
    const published = !paused || (!this.withdrawn && !this.pauseExpired);
    const changed = published === this.withdrawn;
    if (changed && published && this.events.onUploadState) {
      await this.events.onUploadState({ activeCount: 1, hasShareAudio: this.media?.audio });
      if (this.closed) return;
      if (this.paused) {
        await this.events.onUploadState({ activeCount: 0, hasShareAudio: this.media?.audio });
        return;
      }
    }
    await this.client.updateAgoraPublication(...this.identity(config), { paused, published });
    this.withdrawn = !published;
    if (changed && !published && !this.closed && this.events.onUploadState) {
      await this.events.onUploadState({ activeCount: 0, hasShareAudio: this.media?.audio });
    }
  }

  private clearPauseTimer(): void {
    if (this.pauseTimer !== null) clearTimeout(this.pauseTimer);
    this.pauseTimer = null;
  }

  private clearReconnectTimer(): void {
    if (this.reconnectTimer !== null) clearTimeout(this.reconnectTimer);
    this.reconnectTimer = null;
  }

  private withPictureSize(media: SfuMedia, requested: QualityProfile): SfuMedia {
    const layer = media.layers[0];
    return fitsAgoraPicture(layer) ? media : {
      ...media,
      layers: [{ ...layer, ...clampAgoraProfile(requested).resolution }],
    };
  }

  private sendMedia(media: SfuMedia): boolean {
    const config = this.config;
    if (!config || !this.events.send({
      type: "sfu-signal",
      revision: config.revision,
      publicationGeneration: config.publicationGeneration,
      connectionId: config.connectionId,
      kind: "media",
      media,
    })) return false;
    this.media = media;
    return true;
  }

  private onEvent(event: NativeClientEvent): void {
    const config = this.config;
    if (this.closed || !config || event.shareId !== this.shareId ||
      !("publicationGeneration" in event) || event.publicationGeneration !== config.publicationGeneration ||
      event.connectionId !== config.connectionId) return;
    if (event.type === "agora-publication-token-expiring") {
      this.events.send({ type: "refresh-sfu", revision: config.revision });
    } else if (event.type === "agora-publication-state") {
      const { state, reason } = event;
      debugEvent("agora", "connection-state", {
        role: "host", publisher: "native", state, reason,
        errorCode: event.errorCode ?? null, stage: event.stage ?? null,
      });
      if (state === "reconnecting") {
        this.reconnectTimer ??= setTimeout(() => this.fail("transport"),
          this.options.reconnectGraceMs ?? AGORA_RECONNECT_GRACE_MS);
      } else {
        this.clearReconnectTimer();
        if (state !== "connected") this.fail("transport");
      }
    } else if (event.type === "agora-publication-stats") {
      this.reportStats(event);
    }
  }

  private reportStats(event: AgoraStatsEvent): void {
    const { width, height } = event;
    const resolution = width && height ? `${width}x${height}` : null;
    const media = this.media;
    if (media && fitsAgoraPicture(event) &&
      (width !== media.layers[0].width || height !== media.layers[0].height)) {
      this.sendMedia({ ...media, layers: [{ ...media.layers[0], width, height }] });
    }
    if (browserDiagnosticsLevel !== "off") {
      debugEvent("agora", "sender", {
        connectionId: event.connectionId,
        publicationGeneration: event.publicationGeneration,
        role: "agora-send",
        publisher: "native",
        requestedBitrate: event.requestedBitrate,
        encodingMaxBitrate: this.profile?.maxBitrate ?? null,
        serverMaxKbps: null,
        targetSendBitrate: event.targetSendBitrate,
        sendBitrate: event.sendBitrate,
        pushedBitrate: event.pushedBitrate,
        audioSendBitrate: event.audioSendBitrate,
        sendFrameRate: event.sendFrameRate,
        captureFrameRate: null, // The helper measures pushed frames, not capture cadence.
        sendResolution: resolution,
        codecType: "h264",
        h264Profile: event.h264Profile,
        intraRequests: event.intraRequests,
        intraForwarded: event.intraForwarded,
        pushedVideoFrames: event.pushedVideoFrames,
        pushVideoFailures: event.pushVideoFailures,
        skippedDeltaFrames: event.skippedDeltaFrames,
        droppedVideoFrames: event.droppedVideoFrames,
        pushedAudioFrames: event.pushedAudioFrames,
        pushAudioFailures: event.pushAudioFailures,
        droppedAudioFrames: event.droppedAudioFrames,
        txPacketLossRate: event.txPacketLossRate,
        rttMs: event.rttMs,
        published: event.published,
        paused: event.paused,
      });
    }
    this.events.onStats?.({
      ...EMPTY_METRICS,
      sampleTimestampMs: performance.now(),
      sampleWindowMs: event.sampleWindowMs,
      frameWidth: width || null,
      frameHeight: height || null,
      resolution,
      framesPerSecond: event.sendFrameRate,
      bitrateKbps: event.sendBitrate / 1000,
      audioBitrateKbps: event.audioSendBitrate / 1000,
      packetLossPercent: event.txPacketLossRate < 0 ? null : event.txPacketLossRate,
      rttMs: event.rttMs < 0 ? null : event.rttMs,
      codec: "video/h264",
    });
  }

  private fail(stage: SfuPublisherFailureStage): void {
    if (this.closed) return;
    this.failureStage = stage;
    void this.disconnect();
    this.events.onDisconnected();
  }
}
