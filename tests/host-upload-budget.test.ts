import { describe, expect, it } from "vitest";
import {
  computeHostUploadBudget,
  OutboundEdgeRegistry,
  splitDualLayerBudget,
  type HostUploadBudgetInput,
} from "../src/client/media/host-upload-budget";

const budget: HostUploadBudgetInput = {
  totalUploadBitrate: 24_000_000,
  profileMaxBitrate: 20_000_000,
  activeEdges: 1,
  shareAudioEdges: 1,
  hasShareAudio: true,
  screenAudioBitrate: 192_000,
  voiceSendTracks: 0,
  roomVoiceBitrate: 64_000,
};

describe("computeHostUploadBudget", () => {
  it("preserves the exact profile ceiling when unlimited", () => {
    expect(computeHostUploadBudget({ ...budget, totalUploadBitrate: null, profileMaxBitrate: 20_000_123,
      activeEdges: 20, voiceSendTracks: 2 })).toEqual({
      perEdgeCap: 20_000_123, clampedToFloor: false, audioReserve: 320_000, limited: false,
    });
  });

  it.each([
    [1, 24_000_000, 20_000_000],
    [2, 24_000_000, 11_808_000],
    [3, 24_000_000, 7_808_000],
    [20, 24_000_999, 1_008_000],
  ])("shares the available video budget equally across %i edges", (activeEdges, totalUploadBitrate, perEdgeCap) => {
    expect(computeHostUploadBudget({ ...budget, totalUploadBitrate, activeEdges, shareAudioEdges: activeEdges })).toEqual({
      perEdgeCap, clampedToFloor: false, audioReserve: activeEdges * 192_000, limited: activeEdges > 1,
    });
  });

  it("reserves one preview audio track only when the share has audio and there are no remote video edges", () => {
    const preview = { ...budget, totalUploadBitrate: 1_500_999, activeEdges: 0, shareAudioEdges: 0, voiceSendTracks: 2 };
    expect(computeHostUploadBudget(preview)).toEqual({
      perEdgeCap: 1_180_000, clampedToFloor: false, audioReserve: 128_000, limited: true,
    });
    expect(computeHostUploadBudget({ ...preview, hasShareAudio: false }).perEdgeCap).toBe(1_372_000);
    expect(computeHostUploadBudget({ ...preview, totalUploadBitrate: 100_000 })).toMatchObject({
      perEdgeCap: 100_000, clampedToFloor: false,
    });
  });

  it("reserves audio for the edges carrying it and voice for each actual send track", () => {
    expect(computeHostUploadBudget({ ...budget, activeEdges: 3, shareAudioEdges: 1, voiceSendTracks: 3 })).toEqual({
      perEdgeCap: 7_872_000, clampedToFloor: false, audioReserve: 384_000, limited: true,
    });
  });

  it.each([
    [392_000, false],
    [391_999, true],
    [192_000, true],
    [100_000, true],
  ])("applies the remote video floor with a total cap of %i bps", (totalUploadBitrate, clampedToFloor) => {
    expect(computeHostUploadBudget({ ...budget, totalUploadBitrate, activeEdges: 2 })).toEqual({
      perEdgeCap: 100_000, clampedToFloor, audioReserve: 192_000, limited: true,
    });
  });
});

describe("splitDualLayerBudget", () => {
  it("preserves both original targets when they fit, including sub-kbps precision", () => {
    expect(splitDualLayerBudget(800_123, 200_456, 1_000_579)).toEqual({ high: 800_123, low: 200_456 });
  });

  it("splits a reduced budget 4:1 and rounds each target down", () => {
    expect(splitDualLayerBudget(20_000_000, 5_000_000, 12_001_999)).toEqual({ high: 9_601_000, low: 2_400_000 });
  });

  it("keeps a 150 kbps low-layer target when the cap can accommodate it", () => {
    expect(splitDualLayerBudget(20_000_000, 5_000_000, 500_000)).toEqual({ high: 350_000, low: 150_000 });
    expect(splitDualLayerBudget(500_000, 125_000, 500_000)).toEqual({ high: 375_000, low: 125_000 });
  });

  it("keeps tight caps within budget and gives each layer 100 kbps when the cap permits it", () => {
    expect(splitDualLayerBudget(20_000_000, 5_000_000, 199_999)).toEqual({ high: 100_000, low: 99_000 });
    expect(splitDualLayerBudget(20_000_000, 5_000_000, 200_000)).toEqual({ high: 100_000, low: 100_000 });
    for (let cap = 100_000; cap <= 300_000; cap += 1_000) {
      const { high, low } = splitDualLayerBudget(20_000_000, 5_000_000, cap);
      expect(high + low).toBeLessThanOrEqual(cap);
      if (cap >= 200_000) {
        expect(high).toBeGreaterThanOrEqual(low);
        expect(low).toBeGreaterThanOrEqual(100_000);
      }
    }
  });
});

describe("OutboundEdgeRegistry", () => {
  it("counts a prepared candidate once through promotion and removes it on retirement", () => {
    const edges = new OutboundEdgeRegistry();
    expect(edges.update("connection", { kind: "p2p", state: "preparing", hasShareAudio: true })).toBe(true);
    expect(edges.counts).toEqual({ activeEdges: 1, shareAudioEdges: 1 });
    expect(edges.update("connection", { kind: "p2p", state: "connected", hasShareAudio: true })).toBe(false);
    expect(edges.counts).toEqual({ activeEdges: 1, shareAudioEdges: 1 });
    expect(edges.remove("connection")).toBe(true);
    expect(edges.remove("connection")).toBe(false);
    expect(edges.counts).toEqual({ activeEdges: 0, shareAudioEdges: 0 });
  });

  it("ignores both loopback paths alongside a remote edge", () => {
    const edges = new OutboundEdgeRegistry();
    expect(edges.update("preview", { kind: "p2p", local: true, state: "connected", hasShareAudio: true })).toBe(false);
    expect(edges.update("ingress", { kind: "loopback", hasShareAudio: true })).toBe(false);
    expect(edges.update("remote", { kind: "p2p", state: "new", hasShareAudio: false })).toBe(true);
    expect(edges.counts).toEqual({ activeEdges: 1, shareAudioEdges: 0 });
  });

  it("updates P2P audio and removes inactive edges until they reconnect", () => {
    const edges = new OutboundEdgeRegistry();
    edges.update("peer", { kind: "p2p", state: "connecting", hasShareAudio: true });
    expect(edges.update("peer", { kind: "p2p", state: "connected", hasShareAudio: false })).toBe(true);
    expect(edges.counts).toEqual({ activeEdges: 1, shareAudioEdges: 0 });
    expect(edges.update("peer", { kind: "p2p", state: "disconnected", hasShareAudio: false })).toBe(true);
    expect(edges.counts).toEqual({ activeEdges: 0, shareAudioEdges: 0 });
    expect(edges.update("peer", { kind: "p2p", state: "connected", hasShareAudio: true })).toBe(true);
    expect(edges.counts).toEqual({ activeEdges: 1, shareAudioEdges: 1 });
    for (const state of ["failed", "closed"] as const) {
      edges.update("candidate", { kind: "p2p", state: "preparing", hasShareAudio: true });
      expect(edges.update("candidate", { kind: "p2p", state, hasShareAudio: true })).toBe(true);
      expect(edges.counts).toEqual({ activeEdges: 1, shareAudioEdges: 1 });
    }
  });

  it("counts each SFU publication once while it has active layers", () => {
    const edges = new OutboundEdgeRegistry();
    expect(edges.update("sfu", { kind: "sfu", state: "preparing", activeCount: 2, hasShareAudio: true })).toBe(true);
    expect(edges.counts).toEqual({ activeEdges: 1, shareAudioEdges: 1 });
    expect(edges.update("sfu", { kind: "sfu", state: "active", activeCount: 1, hasShareAudio: true })).toBe(false);
    expect(edges.update("sfu", { kind: "sfu", state: "active", activeCount: 0, hasShareAudio: true })).toBe(true);
    expect(edges.counts).toEqual({ activeEdges: 0, shareAudioEdges: 0 });
    for (const state of ["failed", "closed"] as const) {
      expect(edges.update("sfu", { kind: "sfu", state: "active", activeCount: 1, hasShareAudio: true })).toBe(true);
      expect(edges.update("sfu", { kind: "sfu", state, activeCount: 1, hasShareAudio: true })).toBe(true);
      expect(edges.counts).toEqual({ activeEdges: 0, shareAudioEdges: 0 });
    }
  });

  it("reserves an Agora edge during connect and publish and removes it on withdrawal or termination", () => {
    const edges = new OutboundEdgeRegistry();
    for (const state of ["withdrawn", "closed", "failed"] as const) {
      expect(edges.update("agora", { kind: "agora", state: "connecting", hasShareAudio: true })).toBe(true);
      expect(edges.counts).toEqual({ activeEdges: 1, shareAudioEdges: 1 });
      expect(edges.update("agora", { kind: "agora", state: "publishing", hasShareAudio: true })).toBe(false);
      expect(edges.update("agora", { kind: "agora", state, hasShareAudio: true })).toBe(true);
      expect(edges.counts).toEqual({ activeEdges: 0, shareAudioEdges: 0 });
    }
  });
});
