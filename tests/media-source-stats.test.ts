import { describe, expect, it } from "vitest";
import {
  collectConnectionMetricsFromReport,
  collectNativeSenderQualityFromReport,
  createNativeSenderQualityAccumulator,
  createStatsAccumulator,
  maxEncodedVideoFrames,
  mediaSourceRecord,
} from "../src/client/webrtc/stats.ts";
import { projectEncodingMetrics } from "../src/client/media/browser-encoding-stats";
import { EMPTY_METRICS } from "../src/client/types";

function report(timestamp = 1_000, trackIdentifier = "video-track") {
  const records = [
    { id: "video", type: "outbound-rtp", kind: "video", bytesSent: timestamp * 100,
      framesEncoded: timestamp * 30 / 1_000, frameWidth: 1280, frameHeight: 720 },
    { id: "video-source", type: "media-source", kind: "video", trackIdentifier,
      framesPerSecond: 30 },
    { id: "audio", type: "outbound-rtp", kind: "audio", bytesSent: timestamp * 16 },
    { id: "audio-source", type: "media-source", kind: "audio", trackIdentifier: "audio-track" },
    { id: "received", type: "inbound-rtp", kind: "video" },
    { id: "remote", type: "remote-outbound-rtp", kind: "video" },
  ];
  return new Map(records.map((record) => [record.id, { ...record, timestamp }])) as unknown as RTCStatsReport;
}

describe("Browser sender bandwidth limitation", () => {
  // Each 2 s window reports cumulative bytes, durations and the encoder's allocation.
  function window(previous: ReturnType<typeof createStatsAccumulator>, at: number, step: {
    sentKbps: number; targetKbps: number; reason?: string; cpuMs?: number;
  }, totals: { bytes: number; none: number; bandwidth: number; cpu: number }) {
    totals.bytes += step.sentKbps * 1_000 / 8 * 2;
    if (step.cpuMs) totals.cpu += step.cpuMs; else if (step.reason === "bandwidth") totals.bandwidth += 2; else totals.none += 2;
    const stats = new Map([["video", { id: "video", type: "outbound-rtp", kind: "video", timestamp: at,
      bytesSent: totals.bytes, framesEncoded: at * 60 / 1_000, frameWidth: 1920, frameHeight: 1080,
      targetBitrate: step.targetKbps * 1_000, qualityLimitationReason: step.reason ?? (step.cpuMs ? "cpu" : "none"),
      qualityLimitationDurations: { none: totals.none, bandwidth: totals.bandwidth, cpu: totals.cpu, other: 0 } }],
    ["video-source", { id: "video-source", type: "media-source", kind: "video", trackIdentifier: "video-track", timestamp: at }]]);
    return collectConnectionMetricsFromReport(stats as unknown as RTCStatsReport, "send", previous,
      { trackIdentifier: "video-track" }).nativeEdgeQualityState;
  }

  function sender(ceiling: number | null) {
    const previous = createStatsAccumulator();
    previous.videoCeilingBitrate = ceiling;
    const totals = { bytes: 0, none: 0, bandwidth: 0, cpu: 0 };
    let at = 0;
    return (step: Parameters<typeof window>[2]) => window(previous, at += 2_000, step, totals);
  }

  it("reports a held-down allocation as limited even when the encoder blames nothing", () => {
    // The 2026-12-08 relay: 20 Mbps requested, ~2.6 Mbps allocated and fully used, reason "none".
    const next = sender(20_000_000);
    next({ sentKbps: 2_600, targetKbps: 2_600 });
    expect(next({ sentKbps: 2_700, targetKbps: 2_650 })).toBe("degraded");
    expect(next({ sentKbps: 2_500, targetKbps: 2_500 })).toBe("degraded");
  });

  it("treats an estimator still ramping from its low start as unknown, then healthy at the ceiling", () => {
    const next = sender(20_000_000);
    next({ sentKbps: 900, targetKbps: 900 });
    expect(next({ sentKbps: 3_000, targetKbps: 3_000 })).toBe("unknown");
    expect(next({ sentKbps: 9_000, targetKbps: 9_000 })).toBe("unknown");
    expect(next({ sentKbps: 19_000, targetKbps: 20_000 })).toBe("healthy");
  });

  it("does not blame the network for a ceiling it can carry or for content that needs less", () => {
    // A total upload cap lowers the configured ceiling itself; reaching it is healthy.
    const capped = sender(11_808_000);
    capped({ sentKbps: 11_000, targetKbps: 11_808, reason: "bandwidth" });
    expect(capped({ sentKbps: 11_200, targetKbps: 11_808, reason: "bandwidth" })).toBe("healthy");
    const still = sender(20_000_000);
    still({ sentKbps: 800, targetKbps: 6_000 });
    expect(still({ sentKbps: 700, targetKbps: 6_000 })).toBe("healthy");
  });

  it("keeps CPU limitation and the encoder-reason rule when no ceiling is known", () => {
    const cpu = sender(20_000_000);
    cpu({ sentKbps: 20_000, targetKbps: 20_000, cpuMs: 2 });
    expect(cpu({ sentKbps: 20_000, targetKbps: 20_000, cpuMs: 2 })).toBe("degraded");
    const unknownCeiling = sender(null);
    unknownCeiling({ sentKbps: 2_600, targetKbps: 2_600 });
    expect(unknownCeiling({ sentKbps: 2_600, targetKbps: 2_600 })).toBe("healthy");
    expect(unknownCeiling({ sentKbps: 2_600, targetKbps: 2_600, reason: "bandwidth" })).toBe("degraded");
  });
});

describe("Shared encoder member limitation", () => {
  const output = (timestamp: number) => ({ timestamp, frames: timestamp * 60 / 1_000, width: 1920, height: 1080 });
  const state = (transport: "healthy" | "degraded" | "unknown", encoder: "healthy" | "degraded" | "unknown") =>
    projectEncodingMetrics({ ...EMPTY_METRICS, nativeEdgeQualityState: transport },
      { ...EMPTY_METRICS, nativeEdgeQualityState: encoder, sampleTimestampMs: 2_000, sampleWindowMs: 2_000 },
      output(4_000) as never, output(2_000) as never, true).nativeEdgeQualityState;

  it("limits a member when its own connection or the shared encoder is limited", () => {
    expect(state("degraded", "healthy")).toBe("degraded");
    expect(state("healthy", "degraded")).toBe("degraded");
    expect(state("healthy", "healthy")).toBe("healthy");
    expect(state("unknown", "healthy")).toBe("unknown");
    expect(state("degraded", "unknown")).toBe("unknown");
  });
});

describe("sender source statistics", () => {
  it("reads the sole same-kind source without mediaSourceId and resets on replacement", () => {
    const previous = createStatsAccumulator();
    const sample = (timestamp: number, trackIdentifier = "video-track") =>
      collectConnectionMetricsFromReport(report(timestamp, trackIdentifier), "send", previous,
        { trackIdentifier, audioTrackIdentifier: "audio-track" });

    expect(sample(1_000)).toMatchObject({
      trackIdentifier: "video-track", mediaSourceFramesPerSecond: 30,
      resolution: "1280x720", intervalFramesEncoded: null, audioBitrateKbps: null,
    });
    expect(sample(2_000)).toMatchObject({
      intervalFramesEncoded: 30, bitrateKbps: 800, audioBitrateKbps: 128,
    });
    expect(sample(3_000, "replacement")).toMatchObject({
      trackIdentifier: "replacement", intervalFramesEncoded: null, bitrateKbps: null,
    });
    expect(maxEncodedVideoFrames(report(3_000, "replacement"), "video-track")).toBeNull();
    expect(maxEncodedVideoFrames(report(3_000, "replacement"), "replacement")).toBe(90);

    const quality = createNativeSenderQualityAccumulator();
    collectNativeSenderQualityFromReport(report(1_000), "video-track", quality);
    expect(collectNativeSenderQualityFromReport(report(2_000), "video-track", quality))
      .toMatchObject({ bitrateKbps: 800, nativeEdgeQualityState: "unknown" });
  });

  it("restarts only the affected codec's observation window on an existing RTP stream", () => {
    const previous = createStatsAccumulator();
    const sample = (timestamp: number, videoCodec: string, audioCodec: string) => {
      const stats = report(timestamp);
      Object.assign(stats.get("video"), { codecId: videoCodec, ssrc: 12 });
      Object.assign(stats.get("audio"), { codecId: audioCodec, ssrc: 34 });
      return collectConnectionMetricsFromReport(stats, "send", previous,
        { trackIdentifier: "video-track", audioTrackIdentifier: "audio-track" });
    };

    sample(1_000, "VP8", "opus");
    expect(sample(2_000, "VP8", "opus")).toMatchObject({ intervalFramesEncoded: 30, bitrateKbps: 800, audioBitrateKbps: 128 });
    expect(sample(3_000, "H264", "opus")).toMatchObject({ intervalFramesEncoded: null, bitrateKbps: null, audioBitrateKbps: 128 });
    expect(sample(4_000, "H264", "PCMU")).toMatchObject({ intervalFramesEncoded: 30, bitrateKbps: 800, audioBitrateKbps: null });
    expect(sample(5_000, "H264", "PCMU").audioBitrateKbps).toBe(128);
  });

  it.each(["media-source", "outbound-rtp"])("does not infer a source with another %s of the same kind", (type) => {
    const stats = report();
    (stats as unknown as Map<string, unknown>).set("old", {
      id: "old", type, kind: "video", timestamp: 1_000, trackIdentifier: "old-track",
    });
    expect(mediaSourceRecord(stats, stats.get("video"))).toBeNull();
    expect(maxEncodedVideoFrames(stats, "video-track")).toBeNull();
    stats.get("video").mediaSourceId = "video-source";
    expect(maxEncodedVideoFrames(stats, "video-track")).toBe(30);
  });

  it.each(["missing", "received", null, ""])("does not replace an invalid explicit reference (%s)", (mediaSourceId) => {
    const stats = report();
    stats.get("video").mediaSourceId = mediaSourceId;
    expect(mediaSourceRecord(stats, stats.get("video"))).toBeNull();
  });
});
