import type { ConnectionState, IAgoraRTC, IAgoraRTCClient } from "agora-rtc-sdk-ng";
import type { AgoraConfig } from "../../shared/protocol";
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

async function defaultLoader(): Promise<IAgoraRTC> {
  return (await import("agora-rtc-sdk-ng")).default;
}

function configureSdk(sdk: IAgoraRTC): IAgoraRTC {
  sdk.disableLogUpload();
  sdk.setLogLevel(2);
  return sdk;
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
        const client = sdk.createClient({ mode: "live", codec: this.config!.agora.codec });
        this.client = client;
        client.on("token-privilege-will-expire", this.refresh);
        client.on("token-privilege-did-expire", this.fail);
        client.on("crypt-error", this.fail);
        client.on("connection-state-change", this.handleState);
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

  private readonly handleState = (state: ConnectionState): void => {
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
