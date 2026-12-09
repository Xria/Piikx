import type { ConnectionDisconnectedReason, ConnectionState, IAgoraRTC, IAgoraRTCClient } from "agora-rtc-sdk-ng";
import type { AgoraConfig, RuntimeCapabilities } from "../../shared/protocol";
import { getRuntimeCapabilities } from "../lib/api";
import { debugEvent } from "../lib/debug";
import type { SfuConnectionConfig } from "../sfu/peer";

export const AGORA_RECONNECT_GRACE_MS = 10_000;

export type AgoraSdkLoader = () => Promise<IAgoraRTC>;
let sdkPromise: Promise<IAgoraRTC> | undefined;

export function loadAgoraSdk(
  loader: AgoraSdkLoader = defaultLoader,
): Promise<IAgoraRTC> {
  // Share the production import and setup between simultaneous sessions.
  if (loader !== defaultLoader) return loader().then(configureSdk);
  return sdkPromise ??= defaultLoader().then(configureSdk).catch(error => {
    sdkPromise = undefined;
    throw error;
  });
}

/**
 * Settles when a Viewer may join its room. On a Site with Agora relay it first
 * loads the SDK: the server starts a relay route's deadline on assignment, so
 * the download must not run inside it. Failures settle too; without
 * capabilities the Viewer joins as before, and after a failed load the route's
 * own import tries again.
 */
export async function prepareAgoraForViewerJoin(
  capabilities: () => Promise<Pick<RuntimeCapabilities, "agoraRelay">> = getRuntimeCapabilities,
  loader?: AgoraSdkLoader,
): Promise<void> {
  const startedAt = performance.now();
  if (!await capabilities().then(value => value.agoraRelay, () => false)) return;
  const loaded = await loadAgoraSdk(loader).then(() => true, () => false);
  debugEvent("agora", "sdk-preloaded", { loaded, durationMs: Math.round(performance.now() - startedAt) });
}

async function defaultLoader(): Promise<IAgoraRTC> {
  return (await import("agora-rtc-sdk-ng")).default;
}

function configureSdk(sdk: IAgoraRTC): IAgoraRTC {
  sdk.disableLogUpload();
  sdk.setLogLevel(2);
  return sdk;
}

// The SDK's undocumented parameter table. Agora's servers can overwrite
// entries after joining, so Debug reads them back.
type AgoraParameters = {
  setParameter?(key: string, value: unknown): void;
  getParameter?(key: string): unknown;
};

export function agoraParameter(sdk: IAgoraRTC, key: string): unknown {
  try {
    return (sdk as AgoraParameters).getParameter?.(key) ?? null;
  } catch {
    return null;
  }
}

// Agora's Web SDK 4.24.10 matches H264_PROFILE_LEVEL_ID by exact string
// equality against the gateway's recv codec list, which advertises High as
// 64001f (with level-asymmetry-allowed=1) while Chromium reports 640032/640033.
const AGORA_H264_HIGH_PROFILE = "64001f";

function browserSupportsH264High(): boolean {
  if (typeof RTCRtpSender === "undefined") return false;
  for (const codec of RTCRtpSender.getCapabilities("video")?.codecs ?? []) {
    const fmtp = codec.sdpFmtpLine ?? "";
    if (
      codec.mimeType.toLowerCase() === "video/h264" &&
      /packetization-mode=1/.test(fmtp) &&
      /profile-level-id=64[0-9a-f]{4}/i.test(fmtp)
    ) {
      return true;
    }
  }
  return false;
}

// Agora negotiates H.264 Baseline by default. Request its gateway High entry
// only when the browser advertises an H.264 High send profile; if a gateway
// omits 64001f, the SDK falls back to its default choice.
function preferH264High(sdk: IAgoraRTC): void {
  if (browserSupportsH264High()) {
    (sdk as AgoraParameters).setParameter?.("H264_PROFILE_LEVEL_ID", AGORA_H264_HIGH_PROFILE);
  }
}

export function decodeAgoraSalt(base64: string): Uint8Array<ArrayBuffer> {
  const decoded = atob(base64);
  if (decoded.length !== 32) throw new Error("Invalid Agora encryption salt length");
  return Uint8Array.from(decoded, character => character.charCodeAt(0));
}

export interface AgoraSessionOptions {
  onRefreshRequired: (revision: number) => void;
  onFailure: () => void;
  onState?: (state: "connected" | "reconnecting") => void;
  loadSdk?: AgoraSdkLoader;
  reconnectGraceMs?: number;
}

export class AgoraSession {
  sdk: IAgoraRTC | null = null;
  client: IAgoraRTCClient | null = null;
  private config: (SfuConnectionConfig & { agora: AgoraConfig }) | null = null;
  private closed = false;
  private rejoining = false;
  private appliedToken: string | null = null;
  private operation: Promise<unknown> = Promise.resolve();
  private reconnectTimer: ReturnType<typeof setTimeout> | null = null;

  constructor(
    private readonly role: "host" | "audience",
    private readonly options: AgoraSessionOptions,
  ) {}

  get agora(): AgoraConfig | undefined { return this.config?.agora; }

  connect(config: SfuConnectionConfig): Promise<boolean> {
    if (!config.agora || this.config || this.closed) return Promise.resolve(false);
    this.config = { ...config, agora: config.agora };
    return this.queue(async () => {
      try {
        const sdk = await loadAgoraSdk(this.options.loadSdk);
        if (this.closed) return false;
        this.sdk = sdk;
        const codec = this.config!.agora.codec;
        if (this.role === "host" && codec === "h264") preferH264High(sdk);
        const client = sdk.createClient({ mode: "live", codec });
        this.client = client;
        client.on("token-privilege-will-expire", this.refresh);
        client.on("token-privilege-did-expire", this.fail);
        client.on("crypt-error", this.fail);
        client.on("connection-state-change", this.handleState);
        client.on("exception", this.debugException);
        return await this.join(client);
      } catch {
        return false;
      }
    });
  }

  updateConfig(next: SfuConnectionConfig): void {
    const current = this.config;
    if (!current || current.connectionId !== next.connectionId ||
      current.publicationGeneration !== next.publicationGeneration) return;
    this.config = { ...next, agora: next.agora ?? current.agora };
    if (next.agora && next.agora.token !== current.agora.token) {
      void this.queue(async () => {
        const token = this.config?.agora.token;
        if (this.closed || !this.client || !token || token === this.appliedToken) return;
        try {
          await this.client.renewToken(token);
          if (!this.closed) this.appliedToken = token;
        } catch {
          // Expiry and connection events report transport failure.
        }
      });
    }
  }

  rejoin(): Promise<boolean> {
    return this.queue(async () => {
      const client = this.client;
      if (!client || this.closed) return false;
      this.rejoining = true;
      this.clearReconnectTimer();
      try {
        await client.leave();
        return await this.join(client);
      } catch {
        return false;
      } finally {
        this.rejoining = false;
      }
    });
  }

  disconnect(): Promise<void> {
    if (this.closed) return this.operation.then(() => undefined);
    this.closed = true;
    this.clearReconnectTimer();
    const client = this.client;
    this.client = null;
    this.sdk = null;
    this.config = null;
    this.appliedToken = null;
    if (!client) return Promise.resolve();
    client.off("token-privilege-will-expire", this.refresh);
    client.off("token-privilege-did-expire", this.fail);
    client.off("crypt-error", this.fail);
    client.off("connection-state-change", this.handleState);
    client.off("exception", this.debugException);
    return this.queue(() => client.leave().catch(() => undefined));
  }

  private queue<T>(work: () => Promise<T>): Promise<T> {
    const result = this.operation.then(work);
    this.operation = result.catch(() => undefined);
    return result;
  }

  private async join(client: IAgoraRTCClient): Promise<boolean> {
    if (!this.config) return false;
    if (this.role === "audience") {
      await client.setClientRole("audience", { level: this.config.agora.audienceLevel });
    } else {
      await client.setClientRole("host");
    }
    const agora = this.config?.agora;
    if (!agora) return false;
    client.setEncryptionConfig("aes-128-gcm2", agora.encryption.secret, decodeAgoraSalt(agora.encryption.salt));
    await client.join(agora.appId, agora.channel, agora.token, agora.uid);
    if (this.closed) return false;
    this.appliedToken = agora.token;
    return true;
  }

  private readonly refresh = (): void => {
    if (!this.closed && this.config) this.options.onRefreshRequired(this.config.revision);
  };

  private readonly fail = (): void => {
    if (!this.closed) this.options.onFailure();
  };

  // SDK warnings such as low send bitrate or input frame rate; the user id is
  // a media-path identifier and stays out of the report.
  private readonly debugException = (event: { code: number; msg: string }): void => {
    debugEvent("agora", "exception", { role: this.role, code: event.code, message: event.msg });
  };

  private readonly handleState = (
    state: ConnectionState,
    previous?: ConnectionState,
    reason?: ConnectionDisconnectedReason,
  ): void => {
    debugEvent("agora", "connection-state", {
      role: this.role, state, previous: previous ?? null, reason: reason ?? null,
    });
    if (this.closed || this.rejoining) return;
    if (state === "RECONNECTING") {
      if (this.reconnectTimer !== null) return;
      this.reconnectTimer = setTimeout(() => {
        this.reconnectTimer = null;
        this.fail();
      }, this.options.reconnectGraceMs ?? AGORA_RECONNECT_GRACE_MS);
      this.options.onState?.("reconnecting");
    } else if (state === "CONNECTED") {
      this.clearReconnectTimer();
      this.options.onState?.("connected");
    } else if (state === "DISCONNECTED") {
      this.clearReconnectTimer();
      this.fail();
    }
  };

  private clearReconnectTimer(): void {
    if (this.reconnectTimer !== null) clearTimeout(this.reconnectTimer);
    this.reconnectTimer = null;
  }
}
