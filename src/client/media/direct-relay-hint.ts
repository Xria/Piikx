import type { PeerSnapshot } from "../types";

// 5 consecutive 2 s windows (~10 s) exceeds the 3-window quality-convergence
// trigger so brief dips or an in-flight same-parent rebuild do not flash a hint.
export const DIRECT_RELAY_HINT_WINDOWS = 5;

export interface DirectRelayHintContext {
  eligible: boolean;
  shareGeneration: string | null;
  singleDirectPeerId: string | null;
}

/**
 * Tracks persistent bandwidth limitation on a one-to-one Host -> Viewer direct
 * edge so the UI can offer a manual switch to relay without auto-switching.
 */
export class DirectRelayHintTracker {
  private shareGeneration: string | null = null;
  private peerId: string | null = null;
  private lastConnectionId: string | null = null;
  private lastSampleTimestampMs: number | null = null;
  private consecutiveBandwidthLimitedWindows = 0;
  private active = false;
  private dismissedKey: string | null = null;

  observe(context: DirectRelayHintContext, snapshot?: PeerSnapshot | null): boolean {
    if (this.shareGeneration !== context.shareGeneration) {
      this.shareGeneration = context.shareGeneration;
      this.dismissedKey = null;
      this.clearRun();
    }
    if (!context.eligible || !context.shareGeneration || !context.singleDirectPeerId) {
      this.clearRun();
      return false;
    }
    if (this.peerId !== context.singleDirectPeerId) {
      this.clearRun();
      this.peerId = context.singleDirectPeerId;
    }
    const key = `${context.shareGeneration}:${context.singleDirectPeerId}`;
    if (this.dismissedKey === key) {
      this.active = false;
      return false;
    }
    if (!snapshot || snapshot.peerId !== context.singleDirectPeerId) {
      return this.active;
    }
    if (snapshot.connectionState === "failed" || snapshot.connectionState === "closed") {
      this.clearRun();
      this.peerId = context.singleDirectPeerId;
      return false;
    }
    const { sampleTimestampMs, nativeEdgeQualityState, qualityLimitationReason } = snapshot.metrics;
    if (
      sampleTimestampMs === null ||
      !Number.isFinite(sampleTimestampMs) ||
      (this.lastConnectionId === snapshot.connectionId &&
        this.lastSampleTimestampMs !== null &&
        sampleTimestampMs <= this.lastSampleTimestampMs)
    ) {
      return this.active;
    }
    this.lastConnectionId = snapshot.connectionId;
    this.lastSampleTimestampMs = sampleTimestampMs;

    if (nativeEdgeQualityState === "healthy") {
      this.consecutiveBandwidthLimitedWindows = 0;
      this.active = false;
      return false;
    }
    if (nativeEdgeQualityState === "degraded" && qualityLimitationReason === "bandwidth") {
      this.consecutiveBandwidthLimitedWindows += 1;
      if (this.consecutiveBandwidthLimitedWindows >= DIRECT_RELAY_HINT_WINDOWS) {
        this.active = true;
      }
      return this.active;
    }
    if (nativeEdgeQualityState === "degraded") {
      // CPU limitation is local encoder pressure; relay cannot fix it.
      this.consecutiveBandwidthLimitedWindows = 0;
      this.active = false;
      return false;
    }
    // Unknown window (e.g. brief static scene or ramp): reset the streak, but
    // keep an already-shown hint stable until recovery, CPU limit, or dismissal.
    this.consecutiveBandwidthLimitedWindows = 0;
    return this.active;
  }

  dismiss(shareGeneration: string | null, peerId: string | null): void {
    if (shareGeneration && peerId) {
      this.dismissedKey = `${shareGeneration}:${peerId}`;
    }
    this.active = false;
  }

  reset(): void {
    this.shareGeneration = null;
    this.dismissedKey = null;
    this.clearRun();
  }

  private clearRun(): void {
    this.peerId = null;
    this.lastConnectionId = null;
    this.lastSampleTimestampMs = null;
    this.consecutiveBandwidthLimitedWindows = 0;
    this.active = false;
  }
}
