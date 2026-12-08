import { afterEach, describe, expect, it, vi } from "vitest";
import { DEFAULT_QUALITY_SETTINGS, type SignalPayload } from "../src/shared/protocol";
import { EMPTY_METRICS, type PeerSnapshot } from "../src/client/types";
import type { HostPeerEvents } from "../src/client/webrtc/host-peer";
import { NativeMediaIngress, type NativeMediaIngressControl } from "../src/client/native/media-ingress";
import type { NativeClientEvent } from "../src/client/native/wire";

const senders = vi.hoisted(() => ({ current: null as HostPeerEvents | null,
  profiles: [] as unknown[], updates: [] as unknown[] }));
vi.mock("../src/client/webrtc/host-peer", () => ({
  HostPeer: class {
    constructor(readonly peerId: string, _ice: unknown, _stream: unknown, profile: unknown, readonly events: HostPeerEvents) {
      senders.current = events;
      senders.profiles.push(profile);
    }
    async updateProfile(profile: unknown) { senders.updates.push(profile); return true; }
    async updateCaptureProfile(profile: unknown) { senders.updates.push(profile); return true; }
    async start() {
      this.events.sendSignal(this.peerId, { kind: "candidate", connectionId: this.peerId, candidate: null });
      return this.events.sendSignal(this.peerId, {
        kind: "description", connectionId: this.peerId, description: { type: "offer", sdp: "v=0\r\n" },
      });
    }
    async acceptSignal(payload: SignalPayload) {
      if (payload.kind === "description") this.events.onUpdate(snapshot("connected"));
    }
    dispose() {}
  },
}));

function snapshot(connectionState: RTCPeerConnectionState): PeerSnapshot {
  return {
    peerId: "ingress-peer", connectionId: "ingress-connection", connectionState,
    iceConnectionState: "connected", metrics: { ...EMPTY_METRICS }, error: null,
    senderParameters: null, audioSenderParameters: null,
  };
}

function fixture(pending = false, edgeCapacity = 3) {
  vi.stubGlobal("window", globalThis);
  let listener: ((event: NativeClientEvent) => void) | null = null;
  let resolveAnswer!: (value: Awaited<ReturnType<NativeMediaIngressControl["receiveOffer"]>>) => void;
  const answer = { answer: { type: "answer" as const, sdp: "v=0\r\n" }, audio: false };
  const control: NativeMediaIngressControl = {
    receiveOffer: vi.fn<NativeMediaIngressControl["receiveOffer"]>(async () => pending ? new Promise((resolve) => { resolveAnswer = resolve; }) : answer),
    addReceiveCandidate: vi.fn(async () => undefined),
    closeReceiver: vi.fn(async () => undefined),
    onEvent: (next) => { listener = next; return () => { listener = null; }; },
  };
  const onFailed = vi.fn();
  const ingress = new NativeMediaIngress("share_123456", control, onFailed, () => DEFAULT_QUALITY_SETTINGS, edgeCapacity);
  const stream = { getAudioTracks: () => [] } as unknown as MediaStream;
  return { ingress, control, stream, onFailed, answer: () => resolveAnswer(answer), emit: (event: NativeClientEvent) => listener?.(event) };
}

afterEach(() => vi.unstubAllGlobals());

describe("Browser capture Native ingress", () => {
  it.each([3, 20])("retains the selected backend's physical capacity %s", async edgeCapacity => {
    const current = fixture(false, edgeCapacity);
    await current.ingress.start(current.stream, DEFAULT_QUALITY_SETTINGS);
    expect(current.control.receiveOffer).toHaveBeenCalledWith("share_123456", current.ingress.connectionId,
      expect.objectContaining({ type: "offer" }), { iceServers: [] }, edgeCapacity);
    current.ingress.dispose();
  });
  it("keeps its encoder input at the per-edge cap and starts the App receiver with it", async () => {
    const current = fixture();
    senders.profiles.length = senders.updates.length = 0;
    const profile = { ...DEFAULT_QUALITY_SETTINGS, maxBitrate: 20_000_000 };
    expect(await current.ingress.setUploadLimit(12_000_000)).toBe(true);
    await current.ingress.start(current.stream, profile, () => 12_000_000);
    expect(senders.profiles).toEqual([{ ...profile, maxBitrate: 12_000_000 }]);
    expect(current.control.receiveOffer).toHaveBeenCalledWith("share_123456", current.ingress.connectionId,
      expect.objectContaining({ type: "offer" }), { iceServers: [] }, 3, false, 12_000_000);
    await current.ingress.setUploadLimit(8_000_000);
    await current.ingress.updateProfile({ ...profile, maxFramerate: 30 });
    await current.ingress.setUploadLimit(null);
    expect(senders.updates).toEqual([
      { ...profile, maxBitrate: 8_000_000 }, { ...profile, maxFramerate: 30, maxBitrate: 8_000_000 }, { ...profile, maxFramerate: 30 },
    ]);
    current.ingress.dispose();
  });
  it("queues candidates until the Native receiver exists", async () => {
    const current = fixture(true);
    const starting = current.ingress.start(current.stream, DEFAULT_QUALITY_SETTINGS);
    expect(current.control.addReceiveCandidate).not.toHaveBeenCalled();
    current.answer();
    await starting;
    expect(current.control.addReceiveCandidate).toHaveBeenCalledWith("share_123456", current.ingress.connectionId, null);
    current.ingress.dispose();
  });

  it("retires a late receiver after cancellation without reviving the owner", async () => {
    const current = fixture(true);
    const starting = current.ingress.start(current.stream, DEFAULT_QUALITY_SETTINGS);
    const rejected = expect(starting).rejects.toThrow("closed");
    current.ingress.dispose();
    current.answer();
    await rejected;
    expect(current.control.closeReceiver).toHaveBeenCalledTimes(2);
    expect(current.control.addReceiveCandidate).not.toHaveBeenCalled();
    expect(current.onFailed).not.toHaveBeenCalled();
  });

  it("reports loss of the active ingress once", async () => {
    const current = fixture();
    await current.ingress.start(current.stream, DEFAULT_QUALITY_SETTINGS);
    senders.current!.onUpdate(snapshot("failed"));
    senders.current!.onUpdate(snapshot("failed"));
    expect(current.onFailed).toHaveBeenCalledOnce();
    expect(current.control.closeReceiver).toHaveBeenCalledOnce();
  });
});
