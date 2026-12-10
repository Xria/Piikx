import { afterEach, describe, expect, it, vi } from "vitest";
import { AGORA_RECONNECT_GRACE_MS } from "../src/client/agora/client";
import { AGORA_PAUSE_UNPUBLISH_MS } from "../src/client/agora/publisher";
import { NativeClient } from "../src/client/native/client";
import { NATIVE_CLIENT_PORT_START } from "../src/client/native/discovery-ports";
import { NativeAgoraPublisher, shouldUseNativeAgoraPublisher } from "../src/client/native/native-agora-publisher";
import { nativeEventSchema, nativeHealthSchema, publicationResponseSchema, type NativeClientEvent } from "../src/client/native/wire";
import type { SfuConnectionConfig } from "../src/client/sfu/publisher";
import {
  DEFAULT_QUALITY_SETTINGS, agoraConfigSchema, clientMessageSchema, type ClientMessage, type SfuMedia,
} from "../src/shared/protocol";

const debugEvent = vi.hoisted(() => vi.fn());
vi.mock("../src/client/lib/debug", async (importOriginal) => ({
  ...await importOriginal<typeof import("../src/client/lib/debug")>(),
  browserDebugEnabled: true,
  browserDiagnosticsLevel: "debug",
  debugEvent,
}));

const agora = agoraConfigSchema.parse({
  appId: "a".repeat(32),
  channel: "private-test-channel",
  uid: 7,
  publisherUid: 7,
  token: "private-test-token",
  codec: "h264",
  audienceLevel: 1,
  encryption: { secret: "private-test-secret", salt: btoa("a".repeat(32)) },
});
const identity = {
  shareId: "agora_share_1",
  publicationGeneration: "agora_publication_1",
  connectionId: "agora_connection_1",
};
const ids = [identity.shareId, identity.publicationGeneration, identity.connectionId] as const;
const config: SfuConnectionConfig = {
  revision: 1,
  publicationGeneration: identity.publicationGeneration,
  connectionId: identity.connectionId,
  agora,
};
const profile = {
  ...DEFAULT_QUALITY_SETTINGS,
  resolution: { width: 3840, height: 2160 },
  maxBitrate: 8_000_000,
};
const media: SfuMedia = {
  codec: "h264",
  layers: [{ rid: "", width: 0, height: 0, bitrate: profile.maxBitrate }],
  audio: true,
  audioBitrate: 128_000,
};
const eventIdentity = { version: 10, ...identity } as const;
const tokenExpiring = { ...eventIdentity, type: "agora-publication-token-expiring" } as const;
const state = (value: "connected" | "reconnecting" | "failed" | "disconnected" | "closed") =>
  ({ ...eventIdentity, type: "agora-publication-state", state: value, reason: 0 } as const);
const statsEvent = {
  ...eventIdentity,
  type: "agora-publication-stats",
  sampleTimestampMs: 1_765_000_000_000,
  sampleWindowMs: 2_000,
  requestedBitrate: profile.maxBitrate,
  targetSendBitrate: 7_000_000,
  sendBitrate: 6_600_000,
  audioSendBitrate: 128_000,
  pushedBitrate: 6_900_000.5,
  sendFrameRate: 59.5,
  pushedVideoFrames: 119,
  pushVideoFailures: 2,
  skippedDeltaFrames: 3,
  droppedVideoFrames: 4,
  pushedAudioFrames: 200,
  pushAudioFailures: 5,
  droppedAudioFrames: 6,
  txPacketLossRate: -1,
  rttMs: -1,
  intraRequests: 3,
  intraForwarded: 1,
  width: 1600,
  height: 900,
  audio: true,
  audioBitrate: 128_000,
  h264Profile: "640033",
  published: true,
  paused: false,
} as const;

afterEach(() => {
  debugEvent.mockClear();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe("native Agora selection", () => {
  const eligible = {
    nativeMode: true, agora, nativeCodec: "h264", agoraPublish: true, hasShareId: true,
    singleOutput: false, resolution: profile.resolution,
  } as const;

  it.each([
    ["H.264 layered capture at 4K", {}, true],
    ["App without the capability", { agoraPublish: undefined }, false],
    ["App with a disabled helper", { agoraPublish: false }, false],
    ["VP8 capture", { nativeCodec: "vp8" }, false],
    ["VP8 channel", { agora: { codec: "vp8" } }, false],
    ["Browser capture", { nativeMode: false }, false],
    ["missing share identity", { hasShareId: false }, false],
    ["single output at 4K", { singleOutput: true }, false],
    ["single output at 1080p", { singleOutput: true, resolution: { width: 1920, height: 1080 } }, true],
  ] as const)("%s selects native publication only when eligible", (_name, change, expected) => {
    expect(shouldUseNativeAgoraPublisher({ ...eligible, ...change })).toBe(expected);
  });
});

describe("native Agora control wire", () => {
  const health = {
    protocol: 10,
    service: "piik-client",
    port: NATIVE_CLIENT_PORT_START,
    instanceToken: "b".repeat(43),
    nativeMedia: { agoraPublish: true },
  };

  async function connectClient() {
    class Socket extends EventTarget {
      static readonly OPEN = 1;
      static readonly CLOSING = 2;
      static current: Socket;
      readyState = Socket.OPEN;
      protocol = `piik-client-v10.${health.instanceToken}`;
      lastRequest!: { version: number; id: string; type: string };

      constructor() {
        super();
        Socket.current = this;
        queueMicrotask(() => this.dispatchEvent(new Event("open")));
      }

      send(value: string) {
        this.lastRequest = JSON.parse(value);
        if (this.lastRequest.type === "hello") this.respond({ type: "ready" });
      }

      close() {
        this.readyState = Socket.CLOSING;
        this.dispatchEvent(new Event("close"));
      }

      emit(value: unknown) {
        this.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(value) }));
      }

      respond(fields: object) {
        this.emit({ version: 10, id: this.lastRequest.id, ...fields });
      }
    }
    vi.stubGlobal("window", { setTimeout, clearTimeout, location: new URL("http://127.0.0.1/") });
    vi.stubGlobal("document", { visibilityState: "visible" });
    vi.stubGlobal("fetch", vi.fn(async () => Response.json(health)));
    vi.stubGlobal("WebSocket", Socket);
    const client = (await NativeClient.connect({ port: health.port }))!;
    return { client, socket: Socket.current };
  }

  it("parses optional capabilities, strict events and unset network measurements", () => {
    expect(nativeHealthSchema.parse(health).nativeMedia.agoraPublish).toBe(true);
    expect(nativeHealthSchema.parse({ ...health, nativeMedia: {} }).nativeMedia.agoraPublish).toBeUndefined();
    expect(nativeEventSchema.parse(tokenExpiring)).toEqual(tokenExpiring);
    const failure = { ...state("failed"), errorCode: -2, stage: "join" };
    expect(nativeEventSchema.parse(failure)).toEqual(failure);
    expect(nativeEventSchema.parse(statsEvent)).toEqual(statsEvent);
    for (const extra of [{ txPacketLossRate: -2 }, { rttMs: -2 }, { sampleWindowMs: 0 }, { sampleWindowMs: 60_001 }, { token: agora.token }]) {
      expect(nativeEventSchema.safeParse({ ...statsEvent, ...extra }).success).toBe(false);
    }
    expect(publicationResponseSchema.safeParse({
      version: 10, id: "request_1234", type: "publication-media", ...identity, media,
    }).success).toBe(false);
  });

  it("sends the exact requests, accepts zero dimensions and waits for the App to join", async () => {
    vi.useFakeTimers();
    const { client, socket } = await connectClient();
    const preparing = client.prepareAgoraPublication(...ids, agora, profile.maxBitrate, false);
    expect(socket.lastRequest).toEqual({
      version: 10, id: expect.any(String), type: "prepare-agora-publication",
      ...identity, agora: { ...agora, encryption: { ...agora.encryption, mode: "aes-128-gcm2" } },
      maxBitrate: profile.maxBitrate, paused: false,
    });
    await vi.advanceTimersByTimeAsync(15_000);
    socket.respond({ type: "agora-publication-ready", ...identity, media });
    await expect(preparing).resolves.toEqual(media);

    const renewal = client.renewAgoraToken(...ids, "new-private-token");
    expect(socket.lastRequest).toEqual({
      version: 10, id: expect.any(String), type: "renew-agora-token", ...identity, token: "new-private-token",
    });
    socket.respond({ type: "agora-token-renewed" });
    await expect(renewal).resolves.toBeUndefined();

    const update = { maxBitrate: 6_000_000, paused: true, published: false };
    const updating = client.updateAgoraPublication(...ids, update);
    expect(socket.lastRequest).toEqual({
      version: 10, id: expect.any(String), type: "update-agora-publication", ...identity, ...update,
    });
    socket.respond({ type: "agora-publication-updated", ...identity, media });
    await expect(updating).resolves.toEqual(media);

    const received = vi.fn();
    client.onEvent(received);
    for (const event of [state("connected"), tokenExpiring, statsEvent]) socket.emit(event);
    socket.emit({ ...statsEvent, sampleWindowMs: 60_001 });
    expect(received.mock.calls.map(([event]) => event)).toEqual([state("connected"), tokenExpiring, statsEvent]);

    const closing = client.closeAgoraPublication(...ids);
    expect(socket.lastRequest).toEqual({
      version: 10, id: expect.any(String), type: "close-agora-publication", ...identity,
    });
    socket.respond({ type: "agora-publication-closed" });
    await expect(closing).resolves.toBeUndefined();
    const requests = debugEvent.mock.calls.filter(([scope, kind]) => scope === "native" && kind === "request");
    expect(JSON.stringify(requests)).not.toMatch(/private-test-(token|channel|secret)|new-private-token/);
    client.close();
  });

  it("rejects mismatched publication identities and unexpected acknowledgments", async () => {
    const { client, socket } = await connectClient();
    const prepare = client.prepareAgoraPublication(...ids, agora, profile.maxBitrate, true);
    expect(socket.lastRequest).toMatchObject({ paused: true });
    socket.respond({ type: "agora-publication-ready", ...identity, connectionId: "another_connection", media });
    await expect(prepare).rejects.toThrow("identity");
    const updating = client.updateAgoraPublication(...ids, { paused: false });
    socket.respond({ type: "agora-publication-ready", ...identity, media });
    await expect(updating).rejects.toThrow("response type");
    const renewal = client.renewAgoraToken(...ids, "new-private-token");
    socket.respond({ type: "agora-publication-closed" });
    await expect(renewal).rejects.toThrow("token response");
    const closing = client.closeAgoraPublication(...ids);
    socket.respond({ type: "agora-token-renewed" });
    await expect(closing).rejects.toThrow("close response");
    client.close();
  });
});

function fixture(options?: ConstructorParameters<typeof NativeAgoraPublisher>[3]) {
  const listeners = new Set<(event: NativeClientEvent) => void>();
  const closeListeners = new Set<() => void>();
  const client = {
    prepareAgoraPublication: vi.fn(async (..._args: Parameters<NativeClient["prepareAgoraPublication"]>) => media),
    renewAgoraToken: vi.fn(async (..._args: Parameters<NativeClient["renewAgoraToken"]>) => {}),
    updateAgoraPublication: vi.fn(async (..._args: Parameters<NativeClient["updateAgoraPublication"]>) => media),
    closeAgoraPublication: vi.fn(async (..._args: Parameters<NativeClient["closeAgoraPublication"]>) => {}),
    onEvent: (listener: (event: NativeClientEvent) => void) => {
      listeners.add(listener);
      return () => listeners.delete(listener);
    },
    onClose: (listener: () => void) => {
      closeListeners.add(listener);
      return () => closeListeners.delete(listener);
    },
  };
  const events = {
    send: vi.fn((_message: ClientMessage) => true),
    onDisconnected: vi.fn(),
    onStats: vi.fn(),
  };
  const publisher = new NativeAgoraPublisher(client, identity.shareId, events, options);
  return {
    client, events, publisher, listeners, closeListeners,
    emit: (event: NativeClientEvent) => listeners.forEach(listener => listener(event)),
    close: () => closeListeners.forEach(listener => listener()),
  };
}

function deferMedia() {
  let resolve!: (media: SfuMedia) => void;
  const promise = new Promise<SfuMedia>(done => { resolve = done; });
  return { promise, resolve };
}

describe("NativeAgoraPublisher", () => {
  it("publishes without a preview and signals a valid clamped layer before the first frame", async () => {
    const { client, events, publisher } = fixture();
    expect(await publisher.connect({ ...config, agora: { ...agora, codec: "vp8" } })).toBe(false);
    expect(await publisher.connect(config)).toBe(true);
    expect(await publisher.connect(config)).toBe(false);
    expect(await publisher.activate(null, profile)).toBe(true);
    expect(client.prepareAgoraPublication).toHaveBeenCalledWith(...ids, agora, profile.maxBitrate, false);
    const [[message]] = events.send.mock.calls;
    expect(clientMessageSchema.parse(message)).toMatchObject({
      type: "sfu-signal", kind: "media", revision: 1,
      media: { layers: [{ width: 1920, height: 1080, bitrate: profile.maxBitrate }] },
    });
    expect(JSON.stringify(message)).not.toContain(agora.token);
  });

  it("refreshes by current revision and renews credentials delivered both during and after join", async () => {
    const { client, events, publisher, emit } = fixture();
    const pending = deferMedia();
    client.prepareAgoraPublication.mockReturnValueOnce(pending.promise);
    await publisher.connect(config);
    const activating = publisher.activate(null, profile);
    const { agora: _agora, ...address } = config;
    publisher.updateConfig({ ...address, revision: 2 });
    emit({ ...tokenExpiring, shareId: "another_share" });
    emit({ ...tokenExpiring, publicationGeneration: "other_generation" });
    emit({ ...tokenExpiring, connectionId: "other_connection" });
    expect(events.send).not.toHaveBeenCalled();
    emit(tokenExpiring);
    expect(events.send).toHaveBeenCalledWith({ type: "refresh-sfu", revision: 2 });
    publisher.updateConfig({ ...config, revision: 2, agora: { ...agora, token: "during-join" } });
    publisher.updateConfig({ ...address, revision: 3 });
    expect(client.renewAgoraToken).not.toHaveBeenCalled();
    pending.resolve(media);
    await expect(activating).resolves.toBe(true);
    expect(client.renewAgoraToken).toHaveBeenNthCalledWith(1, ...ids, "during-join");
    expect(events.send).toHaveBeenLastCalledWith(expect.objectContaining({ type: "sfu-signal", revision: 3 }));
    publisher.updateConfig({ ...config, revision: 3, agora: { ...agora, token: "after-join" } });
    await vi.waitFor(() => expect(client.renewAgoraToken).toHaveBeenNthCalledWith(2, ...ids, "after-join"));
  });

  it("updates the native bitrate and signals media while source replacement stays App-owned", async () => {
    const { client, events, publisher } = fixture();
    await publisher.connect(config);
    await publisher.activate(null, profile);
    await expect(publisher.replaceStream()).resolves.toBe(true);
    expect(client.updateAgoraPublication).not.toHaveBeenCalled();

    const layer = { rid: "", width: 1280, height: 720, bitrate: 4_000_000 };
    client.updateAgoraPublication.mockResolvedValueOnce({ ...media, layers: [layer] });
    await expect(publisher.updateProfile({ ...profile, maxBitrate: layer.bitrate })).resolves.toBe(true);
    expect(client.updateAgoraPublication).toHaveBeenCalledWith(...ids, { maxBitrate: layer.bitrate });
    expect(events.send).toHaveBeenLastCalledWith(expect.objectContaining({
      type: "sfu-signal", kind: "media", media: { ...media, layers: [layer] },
    }));
  });

  it("pauses, withdraws at the billing deadline, restores, and retires on a restore failure", async () => {
    vi.useFakeTimers();
    const { client, events, publisher } = fixture();
    await publisher.connect(config);
    await publisher.activate(null, profile);
    publisher.setPaused(true);
    await vi.advanceTimersByTimeAsync(AGORA_PAUSE_UNPUBLISH_MS - 1);
    expect(client.updateAgoraPublication).toHaveBeenCalledExactlyOnceWith(...ids, { paused: true, published: true });
    await vi.advanceTimersByTimeAsync(1);
    expect(client.updateAgoraPublication).toHaveBeenNthCalledWith(2, ...ids, { paused: true, published: false });

    publisher.setPaused(false);
    await vi.advanceTimersByTimeAsync(0);
    expect(client.updateAgoraPublication).toHaveBeenNthCalledWith(3, ...ids, { paused: false, published: true });
    expect(events.onDisconnected).not.toHaveBeenCalled();

    publisher.setPaused(true);
    await vi.advanceTimersByTimeAsync(AGORA_PAUSE_UNPUBLISH_MS);
    client.updateAgoraPublication.mockRejectedValueOnce(new Error("restore failed"));
    publisher.setPaused(false);
    await vi.advanceTimersByTimeAsync(0);
    expect(events.onDisconnected).toHaveBeenCalledOnce();
    expect(publisher.getFailureStage()).toBe("video-publish");
    expect(client.closeAgoraPublication).toHaveBeenCalledExactlyOnceWith(...ids);
  });

  it("reconciles a pause and withdrawal that happen during join", async () => {
    vi.useFakeTimers();
    const { client, publisher } = fixture({ pauseUnpublishMs: 20 });
    const pending = deferMedia();
    client.prepareAgoraPublication.mockReturnValueOnce(pending.promise);
    await publisher.connect(config);
    const activating = publisher.activate(null, profile);
    publisher.setPaused(true);
    await vi.advanceTimersByTimeAsync(20);
    expect(client.updateAgoraPublication).not.toHaveBeenCalled();
    pending.resolve(media);
    await expect(activating).resolves.toBe(true);
    expect(client.updateAgoraPublication).toHaveBeenCalledExactlyOnceWith(...ids, { paused: true, published: false });
  });

  it("cancels the reconnect timer on recovery and closes after the next timeout", async () => {
    vi.useFakeTimers();
    const { client, events, publisher, emit } = fixture();
    await publisher.connect(config);
    await publisher.activate(null, profile);
    emit(state("reconnecting"));
    await vi.advanceTimersByTimeAsync(AGORA_RECONNECT_GRACE_MS - 1);
    emit(state("connected"));
    await vi.advanceTimersByTimeAsync(AGORA_RECONNECT_GRACE_MS);
    expect(events.onDisconnected).not.toHaveBeenCalled();
    expect(debugEvent).toHaveBeenCalledWith("agora", "connection-state", {
      role: "host", publisher: "native", state: "connected", reason: 0,
      errorCode: null, stage: null,
    });

    emit(state("reconnecting"));
    await vi.advanceTimersByTimeAsync(AGORA_RECONNECT_GRACE_MS);
    expect(events.onDisconnected).toHaveBeenCalledOnce();
    expect(client.closeAgoraPublication).toHaveBeenCalledExactlyOnceWith(...ids);
    expect(publisher.getFailureStage()).toBe("transport");
  });

  it.each(["failed", "disconnected", "closed", "socket close"] as const)("retires a publication on %s", async failure => {
    const { client, events, publisher, emit, close } = fixture();
    await publisher.connect(config);
    await publisher.activate(null, profile);
    if (failure === "socket close") close();
    else emit({ ...state(failure), errorCode: 17, stage: "connection" });
    if (failure !== "socket close") {
      expect(debugEvent).toHaveBeenCalledWith("agora", "connection-state", {
        role: "host", publisher: "native", state: failure, reason: 0,
        errorCode: 17, stage: "connection",
      });
    }
    expect(events.onDisconnected).toHaveBeenCalledOnce();
    expect(client.closeAgoraPublication).toHaveBeenCalledExactlyOnceWith(...ids);
    expect(publisher.getFailureStage()).toBe("transport");
  });

  it("reports SDK stats and A1 diagnostics without credentials and updates valid changed dimensions", async () => {
    const { events, publisher, emit } = fixture();
    await publisher.connect(config);
    await publisher.activate(null, profile);
    events.send.mockClear();
    emit(statsEvent);
    expect(events.onStats).toHaveBeenLastCalledWith(expect.objectContaining({
      sampleTimestampMs: expect.any(Number), sampleWindowMs: 2_000, resolution: "1600x900",
      frameWidth: 1600, frameHeight: 900, framesPerSecond: 59.5, bitrateKbps: 6600,
      packetLossPercent: null, rttMs: null, codec: "video/h264",
    }));
    expect(events.onStats.mock.calls[0][0].sampleTimestampMs).not.toBe(statsEvent.sampleTimestampMs);
    expect(events.send).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({
      type: "sfu-signal", kind: "media",
      media: { ...media, layers: [{ ...media.layers[0], width: 1600, height: 900 }] },
    }));
    const [[, , details]] = debugEvent.mock.calls.filter(([scope, kind]) => scope === "agora" && kind === "sender");
    expect(details).toEqual({
      publicationGeneration: identity.publicationGeneration, connectionId: identity.connectionId,
      role: "agora-send", publisher: "native", requestedBitrate: 8_000_000, encodingMaxBitrate: 8_000_000,
      serverMaxKbps: null, targetSendBitrate: 7_000_000, sendBitrate: 6_600_000, pushedBitrate: 6_900_000.5,
      audioSendBitrate: 128_000, sendFrameRate: 59.5, captureFrameRate: null, sendResolution: "1600x900",
      codecType: "h264", h264Profile: "640033", intraRequests: 3, intraForwarded: 1,
      pushedVideoFrames: 119, pushVideoFailures: 2, skippedDeltaFrames: 3, droppedVideoFrames: 4,
      pushedAudioFrames: 200, pushAudioFailures: 5, droppedAudioFrames: 6,
      txPacketLossRate: -1, rttMs: -1, published: true, paused: false,
    });
    emit({ ...statsEvent, rttMs: 55, txPacketLossRate: 6 });
    expect(events.onStats).toHaveBeenLastCalledWith(expect.objectContaining({ rttMs: 55, packetLossPercent: 6 }));
    emit({ ...statsEvent, width: 2560, height: 1440 });
    emit({ ...statsEvent, width: 0, height: 0 });
    expect(events.send).toHaveBeenCalledOnce();
  });

  it("cancels an in-flight prepare and ignores a late join acknowledgment", async () => {
    const { client, events, publisher, listeners, closeListeners } = fixture();
    const pending = deferMedia();
    client.prepareAgoraPublication.mockReturnValueOnce(pending.promise);
    await publisher.connect(config);
    const activating = publisher.activate(null, profile);
    await expect(publisher.deactivate()).resolves.toBe(true);
    expect(client.closeAgoraPublication).toHaveBeenCalledExactlyOnceWith(...ids);
    expect(listeners.size).toBe(0);
    expect(closeListeners.size).toBe(0);
    pending.resolve(media);
    await expect(activating).resolves.toBe(false);
    await publisher.disconnect();
    await expect(publisher.replaceStream()).resolves.toBe(false);
    expect(client.closeAgoraPublication).toHaveBeenCalledOnce();
    expect(events.send).not.toHaveBeenCalled();
  });

  it("closes a failed prepare and swallows a close error", async () => {
    const { client, publisher } = fixture();
    client.prepareAgoraPublication.mockRejectedValueOnce(new Error("join failed"));
    client.closeAgoraPublication.mockRejectedValueOnce(new Error("control closed"));
    await publisher.connect(config);
    await expect(publisher.activate(null, profile)).resolves.toBe(false);
    expect(publisher.getFailureStage()).toBe("video-publish");
    await expect(publisher.disconnect()).resolves.toBeUndefined();
    expect(client.closeAgoraPublication).toHaveBeenCalledExactlyOnceWith(...ids);
  });
});
