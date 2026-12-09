import { describe, expect, it } from "vitest";
import { DIRECT_RELAY_HINT_WINDOWS, DirectRelayHintTracker } from "../src/client/media/direct-relay-hint";
import { EMPTY_METRICS, type PeerSnapshot } from "../src/client/types";

function snapshot(
  timestampMs: number,
  state: PeerSnapshot["metrics"]["nativeEdgeQualityState"],
  reason: PeerSnapshot["metrics"]["qualityLimitationReason"],
  options: { peerId?: string; connectionId?: string; connectionState?: RTCPeerConnectionState } = {},
): PeerSnapshot {
  return {
    peerId: options.peerId ?? "viewer-1",
    connectionId: options.connectionId ?? "conn-1",
    connectionState: options.connectionState ?? "connected",
    iceConnectionState: "connected",
    metrics: {
      ...EMPTY_METRICS,
      sampleTimestampMs: timestampMs,
      nativeEdgeQualityState: state,
      qualityLimitationReason: reason,
    },
    error: null,
    senderParameters: null,
    audioSenderParameters: null,
  };
}

const eligible = { eligible: true, shareGeneration: "share-1", singleDirectPeerId: "viewer-1" };

describe("DirectRelayHintTracker", () => {
  it("activates only after persistent bandwidth-limited windows and ignores duplicate timestamps", () => {
    const tracker = new DirectRelayHintTracker();
    for (let i = 1; i < DIRECT_RELAY_HINT_WINDOWS; i++) {
      expect(tracker.observe(eligible, snapshot(i * 2_000, "degraded", "bandwidth"))).toBe(false);
    }
    // Duplicate sample timestamp must not advance the streak.
    expect(tracker.observe(eligible, snapshot((DIRECT_RELAY_HINT_WINDOWS - 1) * 2_000, "degraded", "bandwidth"))).toBe(false);
    expect(tracker.observe(eligible, snapshot(DIRECT_RELAY_HINT_WINDOWS * 2_000, "degraded", "bandwidth"))).toBe(true);

    // Unknown window keeps an already-shown hint steady; healthy clears it immediately.
    expect(tracker.observe(eligible, snapshot((DIRECT_RELAY_HINT_WINDOWS + 1) * 2_000, "unknown", null))).toBe(true);
    expect(tracker.observe(eligible, snapshot((DIRECT_RELAY_HINT_WINDOWS + 2) * 2_000, "healthy", "none"))).toBe(false);
  });

  it("never triggers on CPU limitation and clears an active hint if limitation shifts to CPU", () => {
    const tracker = new DirectRelayHintTracker();
    for (let i = 1; i <= DIRECT_RELAY_HINT_WINDOWS + 2; i++) {
      expect(tracker.observe(eligible, snapshot(i * 2_000, "degraded", "cpu"))).toBe(false);
    }
    for (let i = 1; i <= DIRECT_RELAY_HINT_WINDOWS; i++) {
      tracker.observe(eligible, snapshot(20_000 + i * 2_000, "degraded", "bandwidth"));
    }
    expect(tracker.observe(eligible)).toBe(true);
    expect(tracker.observe(eligible, snapshot(40_000, "degraded", "cpu"))).toBe(false);
  });

  it("stays dismissed for the same share and viewer, then resets on a new share or viewer", () => {
    const tracker = new DirectRelayHintTracker();
    for (let i = 1; i <= DIRECT_RELAY_HINT_WINDOWS; i++) {
      tracker.observe(eligible, snapshot(i * 2_000, "degraded", "bandwidth"));
    }
    expect(tracker.observe(eligible)).toBe(true);
    tracker.dismiss("share-1", "viewer-1");
    expect(tracker.observe(eligible, snapshot(20_000, "degraded", "bandwidth"))).toBe(false);

    // Switching to another viewer or starting a new share re-enables the hint.
    const nextShare = { eligible: true, shareGeneration: "share-2", singleDirectPeerId: "viewer-1" };
    for (let i = 1; i < DIRECT_RELAY_HINT_WINDOWS; i++) {
      expect(tracker.observe(nextShare, snapshot(30_000 + i * 2_000, "degraded", "bandwidth"))).toBe(false);
    }
    expect(tracker.observe(nextShare, snapshot(30_000 + DIRECT_RELAY_HINT_WINDOWS * 2_000, "degraded", "bandwidth"))).toBe(true);
  });

  it("clears when leaving one-to-one direct eligibility", () => {
    const tracker = new DirectRelayHintTracker();
    for (let i = 1; i <= DIRECT_RELAY_HINT_WINDOWS; i++) {
      tracker.observe(eligible, snapshot(i * 2_000, "degraded", "bandwidth"));
    }
    expect(tracker.observe(eligible)).toBe(true);
    expect(tracker.observe({ ...eligible, eligible: false })).toBe(false);
    expect(tracker.observe(eligible)).toBe(false);
  });
});
