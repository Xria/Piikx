import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { BrowserEncodingPool } from "../src/client/media/browser-encoding-pool";
import { BrowserEncodingProducer } from "../src/client/media/browser-encoding-producer";
import type { BrowserEncodingOutput } from "../src/client/media/browser-encoding-output";
import { QUALITY_PROFILES } from "../src/client/media/quality";

const codec = { mimeType: "video/VP8", clockRate: 90_000 };
const profile = QUALITY_PROFILES["1080p30"];
const source = { kind: "video", readyState: "live", enabled: true, id: "source" } as MediaStreamTrack;
const producers = new Map<BrowserEncodingProducer, {
  budget: number; bitrate: number; bytes: number; frames: number; fps: number; width: number; height: number; reason: string;
}>();
let pool: BrowserEncodingPool;

function stats(row: Record<string, unknown>, negotiated: RTCRtpCodec = codec): RTCStatsReport {
  return new Map([
    ["video", { id: "video", timestamp: Date.now(), type: "outbound-rtp", kind: "video", codecId: "codec", ...row }],
    ["codec", { id: "codec", timestamp: Date.now(), type: "codec", ...negotiated }],
  ]) as unknown as RTCStatsReport;
}

function member(budget = 2_000_000, configureCarrier = async () => true) {
  const demand = { budget, codec: { ...codec } as RTCRtpCodec };
  let producerId: string | null = null;
  const select = vi.fn((id: string, _requestKey: () => Promise<void>, selected: () => void,
    accept: (metadata: RTCEncodedVideoFrameMetadata) => boolean) => {
    const [, output] = [...producers].find(([producer]) => producer.id === id)!;
    if (!accept({ width: output.width, height: output.height })) return;
    producerId = id;
    selected();
  });
  const cancelSelection = vi.fn(() => true);
  const encoded = {
    select, cancelSelection, push: vi.fn(), passthrough: vi.fn(() => { producerId = null; }), setPaused: vi.fn(),
    snapshot: () => ({ frames: producerId ? 30 : 0, width: 1920, height: 1080, timestamp: Date.now(), lastProducerId: producerId }),
  } as unknown as BrowserEncodingOutput;
  const connection = { connectionState: "connected", getStats: vi.fn(async () => stats({ targetBitrate: demand.budget }, demand.codec)) };
  const fatal = vi.fn();
  const handle = pool.create(source, {} as RTCRtpSender, connection as unknown as RTCPeerConnection, profile,
    encoded, configureCarrier, async () => undefined, fatal)!;
  return { demand, select, cancelSelection, fatal, handle, encoded, connection, producerId: () => producerId };
}

async function sample(count = 1) {
  await vi.advanceTimersByTimeAsync(500 * count);
}

function holdNextProducerStart(): () => void {
  let ready!: () => void;
  const start = vi.mocked(BrowserEncodingProducer.prototype.start).getMockImplementation()!;
  vi.mocked(BrowserEncodingProducer.prototype.start).mockImplementationOnce(async function (this: BrowserEncodingProducer, budget) {
    await start.call(this, budget);
    await new Promise<void>((resolve) => { ready = resolve; });
  });
  return () => ready();
}

beforeEach(() => {
  vi.useFakeTimers();
  vi.stubGlobal("RTCRtpSender", { getCapabilities: () => ({ codecs: [codec] }) });
  producers.clear();
  vi.spyOn(BrowserEncodingProducer.prototype, "start").mockImplementation(async function (this: BrowserEncodingProducer, budget) {
    producers.set(this, { budget: budget!, bitrate: budget! / 2, bytes: 0, frames: 0, fps: 30,
      width: 1920, height: 1080, reason: "none" });
  });
  vi.spyOn(BrowserEncodingProducer.prototype, "report").mockImplementation(async function (this: BrowserEncodingProducer) {
    const output = producers.get(this)!;
    output.bytes += output.bitrate / 16;
    output.frames += output.fps / 2;
    return stats({ bytesSent: output.bytes, framesEncoded: output.frames, frameWidth: output.width, frameHeight: output.height,
      qualityLimitationReason: output.reason });
  });
  vi.spyOn(BrowserEncodingProducer.prototype, "update").mockImplementation(async function (this: BrowserEncodingProducer, _profile, budget) {
    producers.get(this)!.budget = budget!;
  });
  vi.spyOn(BrowserEncodingProducer.prototype, "setPaused").mockImplementation(() => undefined);
  vi.spyOn(BrowserEncodingProducer.prototype, "dispose").mockImplementation(() => undefined);
  pool = new BrowserEncodingPool();
});

afterEach(() => {
  pool.dispose();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe("Browser encoding pool ownership", () => {
  it("keeps a single consumer on ordinary passthrough and enters, leaves and re-enters pooling with a compatible sibling", async () => {
    let rawFrames = 30;
    const first = member(4_000_000);
    vi.spyOn(first.encoded, "snapshot").mockImplementation(() => ({
      frames: first.producerId() ? 60 : rawFrames,
      width: 1920,
      height: 1080,
      timestamp: Date.now(),
      lastProducerId: first.producerId(),
    }));
    first.connection.getStats.mockImplementation(async () => stats({
      targetBitrate: first.demand.budget,
      frameWidth: 1920,
      frameHeight: 1080,
      framesPerSecond: 30,
    }, first.demand.codec));
    expect(first.handle.carrierScale()).toBeUndefined();
    expect(first.encoded.passthrough).toHaveBeenCalledOnce();
    await sample(6);
    expect(producers.size).toBe(0);
    expect(first.producerId()).toBeNull();

    const second = member(4_000_000);
    await sample(4);
    expect(producers.size).toBe(1);
    const [firstProducer, firstOutput] = [...producers][0]!;
    expect(firstOutput.budget).toBe(4_000_000);
    expect(first.producerId()).toBe(firstProducer.id);
    expect(second.producerId()).toBe(firstProducer.id);
    expect(first.handle.carrierScale()).toBeDefined();

    second.handle.dispose();
    await vi.advanceTimersByTimeAsync(0);
    expect(first.producerId()).toBeNull();
    expect(first.handle.carrierScale()).toBeUndefined();
    expect(firstProducer.dispose).toHaveBeenCalledOnce();

    rawFrames = 90;
    const third = member(4_000_000);
    await sample(4);
    expect(producers.size).toBe(2);
    const secondProducer = [...producers.keys()][1]!;
    expect(first.producerId()).toBe(secondProducer.id);
    expect(third.producerId()).toBe(secondProducer.id);
    expect(first.fatal).not.toHaveBeenCalled();
  });

  it("matches H.264 negotiated levels within the same asymmetric profile and rejects incompatible H.264 fmtp", async () => {
    const localHigh = {
      mimeType: "video/H264",
      clockRate: 90_000,
      sdpFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=640033",
    };
    vi.stubGlobal("RTCRtpSender", { getCapabilities: () => ({ codecs: [codec, localHigh] }) });

    const first = member(4_000_000), second = member(4_000_000);
    first.demand.codec = {
      mimeType: "video/H264",
      clockRate: 90_000,
      sdpFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=64001f",
    };
    second.demand.codec = {
      mimeType: "video/H264",
      clockRate: 90_000,
      sdpFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=640032",
    };
    await sample(4);
    expect(producers.size).toBe(1);
    const shared = [...producers.keys()][0]!;
    expect(first.producerId()).toBe(shared.id);
    expect(second.producerId()).toBe(shared.id);

    // Cross-profile, non-asymmetric, packetization-mode=0, or extra fmtp bounds stay on ordinary passthrough.
    for (const badFmtp of [
      "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
      "packetization-mode=1;profile-level-id=64001f",
      "level-asymmetry-allowed=1;packetization-mode=0;profile-level-id=64001f",
      "level-asymmetry-allowed=1;max-fs=1200;packetization-mode=1;profile-level-id=64001f",
    ]) {
      const rejected = member(4_000_000);
      rejected.demand.codec = { mimeType: "video/H264", clockRate: 90_000, sdpFmtpLine: badFmtp };
      await sample(2);
      expect(rejected.producerId()).toBeNull();
      expect(rejected.fatal).not.toHaveBeenCalled();
      rejected.handle.dispose();
    }
    expect(first.producerId()).toBe(shared.id);
    expect(second.producerId()).toBe(shared.id);
  });

  it("does not pool two members on the same source when they negotiated different codecs", async () => {
    const h264 = {
      mimeType: "video/H264",
      clockRate: 90_000,
      sdpFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=640033",
    };
    vi.stubGlobal("RTCRtpSender", { getCapabilities: () => ({ codecs: [codec, h264] }) });
    const vp8Member = member(), h264Member = member();
    h264Member.demand.codec = h264;
    await sample(4);
    expect(producers.size).toBe(0);
    expect(vp8Member.producerId()).toBeNull();
    expect(h264Member.producerId()).toBeNull();
  });

  it("keeps sampling healthy members after retiring a pending connection stats wait", async () => {
    const retired = member(), healthyA = member(), healthyB = member();
    retired.connection.getStats.mockReturnValueOnce(new Promise(() => {}));
    await sample();
    retired.handle.dispose();
    await sample(4);
    expect(healthyA.producerId()).not.toBeNull();
    expect(healthyB.producerId()).toBe(healthyA.producerId());
    expect(healthyA.connection.getStats).toHaveBeenCalledTimes(5);
    expect(healthyA.fatal).not.toHaveBeenCalled();
  });

  it.each(["false", "rejected"])("isolates a connection's %s carrier attachment from its shared source", async (outcome) => {
    const healthyA = member(), healthyB = member();
    let finish!: (applied: boolean) => void, reject!: (error: Error) => void;
    const configure = vi.fn().mockImplementationOnce(() => new Promise<boolean>((yes, no) => { finish = yes; reject = no; }))
      .mockResolvedValue(true);
    const failed = member(2_000_000, configure);
    await sample(4);
    const producer = [...producers.keys()][0]!;
    expect(failed.producerId()).toBe(producer.id);
    vi.mocked(healthyA.encoded.passthrough).mockClear();
    vi.mocked(healthyB.encoded.passthrough).mockClear();
    vi.mocked(failed.encoded.passthrough).mockClear();

    if (outcome === "false") finish(false);
    else reject(new Error("connection sender retired"));
    await vi.advanceTimersByTimeAsync(0);
    expect(failed.encoded.passthrough).toHaveBeenCalledOnce();
    expect(configure).toHaveBeenCalledTimes(2);
    expect(failed.fatal).not.toHaveBeenCalled();
    expect(healthyA.encoded.passthrough).not.toHaveBeenCalled();
    expect(healthyB.encoded.passthrough).not.toHaveBeenCalled();
    expect(healthyA.producerId()).toBe(producer.id);
    expect(healthyB.producerId()).toBe(producer.id);
    expect(producer.dispose).not.toHaveBeenCalled();
    const later = member();
    expect(later.handle).not.toBeNull();
    await sample(3);
    expect(later.producerId()).toBe(producer.id);
  });

  it.each(["joining", "active", "changed"])("isolates codec fallback for a %s member from healthy siblings", async (state) => {
    const healthyA = member(), healthyB = member();
    let limited = state === "joining" ? null : member();
    await sample(4);
    const producer = [...producers.keys()][0]!;
    limited ??= member();
    vi.mocked(healthyA.encoded.passthrough).mockClear();
    vi.mocked(healthyB.encoded.passthrough).mockClear();
    vi.mocked(limited.encoded.passthrough).mockClear();
    if (state === "changed") {
      limited.demand.codec = { mimeType: "video/H264", clockRate: 90_000,
        sdpFmtpLine: "packetization-mode=1;profile-level-id=42e01f" };
      vi.stubGlobal("RTCRtpSender", { getCapabilities: () => ({ codecs: [codec, limited!.demand.codec] }) });
    } else limited.demand.codec = { ...codec, sdpFmtpLine: "max-fr=15;max-fs=1200" };
    await sample(3);

    expect(limited.encoded.passthrough).toHaveBeenCalledTimes(1);
    expect(limited.fatal).not.toHaveBeenCalled();
    expect(healthyA.producerId()).toBe(producer.id);
    expect(healthyB.producerId()).toBe(producer.id);
    expect(healthyA.encoded.passthrough).not.toHaveBeenCalled();
    expect(healthyB.encoded.passthrough).not.toHaveBeenCalled();
    expect(producer.dispose).not.toHaveBeenCalled();
    const later = member();
    expect(later.handle).not.toBeNull();
    await sample(3);
    expect(later.producerId()).toBe(producer.id);
  });

  it("pauses a shared producer immediately when its last active member leaves", async () => {
    const first = member(), second = member(), third = member();
    await sample(4);
    const producer = [...producers.keys()][0]!;
    expect(first.producerId()).toBe(producer.id);
    expect(second.producerId()).toBe(producer.id);
    expect(third.producerId()).toBe(producer.id);

    first.handle.setPaused(true);
    second.handle.setPaused(true);
    expect(producer.setPaused).toHaveBeenLastCalledWith(false);
    third.handle.dispose();
    await vi.advanceTimersByTimeAsync(0);
    expect(producer.setPaused).toHaveBeenLastCalledWith(true);
    expect(producer.dispose).not.toHaveBeenCalled();

    first.handle.setPaused(false);
    expect(producer.setPaused).toHaveBeenLastCalledWith(false);
    expect(first.producerId()).toBe(producer.id);
  });

  it("pauses a shared producer only when all of its members pause", async () => {
    const first = member(), second = member();
    await sample(4);
    expect(producers.size).toBe(1);
    const producer = [...producers.keys()][0]!;

    first.handle.setPaused(true);
    expect(producer.setPaused).toHaveBeenLastCalledWith(false);
    second.handle.setPaused(true);
    expect(producer.setPaused).toHaveBeenLastCalledWith(true);
    first.handle.setPaused(false);
    expect(producer.setPaused).toHaveBeenLastCalledWith(false);
    expect(first.producerId()).toBe(second.producerId());
    expect(producer.dispose).not.toHaveBeenCalled();
  });

  it("selects a prepared producer without waiting for another budget sample", async () => {
    const ready = holdNextProducerStart();
    const first = member(), second = member();
    await sample();
    expect(first.select).not.toHaveBeenCalled();
    expect(second.select).not.toHaveBeenCalled();
    ready();
    await vi.advanceTimersByTimeAsync(0);
    const producerId = [...producers.keys()][0]!.id;
    expect(first.producerId()).toBe(producerId);
    expect(second.producerId()).toBe(producerId);
  });

  it("keeps a shared encoder through a bitrate spike with unchanged native demand", async () => {
    const first = member(), second = member();
    await sample(4);
    expect(producers.size).toBe(1);
    const [producer, output] = [...producers][0];
    expect(first.producerId()).toBe(producer.id);
    expect(second.producerId()).toBe(producer.id);

    output.bitrate = output.budget + 16;
    await sample();
    output.bitrate = output.budget / 2;
    await sample(2);

    expect(producers.size).toBe(1);
    expect(first.select).toHaveBeenCalledTimes(1);
    expect(second.select).toHaveBeenCalledTimes(1);
    expect(producer.dispose).not.toHaveBeenCalled();
  });

  it("updates shared demand in place through a lower rate and recovery", async () => {
    const first = member(), second = member();
    await sample(4);
    const [producer, output] = [...producers][0];
    first.demand.budget = second.demand.budget = 500_000;
    await sample(2);

    expect(producers.size).toBe(1);
    expect(output.budget).toBe(500_000);
    expect(producer.update).toHaveBeenCalledWith(profile, 500_000);
    first.demand.budget = second.demand.budget = 2_000_000;
    await sample(2);
    expect(output.budget).toBe(2_000_000);
    expect(producers.size).toBe(1);
    expect(producer.dispose).not.toHaveBeenCalled();
    expect(first.select).toHaveBeenCalledTimes(1);
    expect(second.select).toHaveBeenCalledTimes(1);
  });

  it("lowers a same-source upload cap for every member in place without splitting the producer", async () => {
    const first = member(), second = member();
    await sample(4);
    const [producer, output] = [...producers][0];
    const capped = { ...profile, maxBitrate: Math.floor(profile.maxBitrate / 2) };
    // The page publishes one cap to every same-source sender in one synchronous turn.
    first.handle.updateProfile(capped);
    second.handle.updateProfile(capped);
    await vi.advanceTimersByTimeAsync(0);
    expect(producer.update).toHaveBeenCalledExactlyOnceWith(capped, expect.any(Number));
    expect(output.budget).toBeLessThanOrEqual(capped.maxBitrate);
    await sample(4);
    expect(producers.size).toBe(1);
    expect(producer.dispose).not.toHaveBeenCalled();
    expect(first.select).toHaveBeenCalledTimes(1);
    expect(second.select).toHaveBeenCalledTimes(1);
  });

  it("gives a weaker child its own rate owner and reunites it after recovery", async () => {
    const strong = member(), weak = member();
    await sample(4);
    const [original, output] = [...producers][0];
    weak.demand.budget = 500_000;
    await sample(3);

    expect(producers.size).toBe(2);
    expect(strong.producerId()).toBe(original.id);
    expect(weak.producerId()).not.toBe(original.id);
    expect(output.budget).toBe(2_000_000);
    expect(strong.select).toHaveBeenCalledTimes(1);

    weak.demand.budget = 2_000_000;
    await sample(3);
    expect(weak.producerId()).toBe(original.id);
    expect(producers.size).toBe(2);
    expect(strong.fatal).not.toHaveBeenCalled();
    expect(weak.fatal).not.toHaveBeenCalled();
  });

  it("does not move a healthy child to a lower-budget output with briefly higher FPS", async () => {
    const strong = member(), weak = member();
    await sample(4);
    const [original, originalOutput] = [...producers][0];
    weak.demand.budget = 500_000;
    await sample(3);
    const [candidate, candidateOutput] = [...producers][1];

    originalOutput.fps = 27;
    candidateOutput.fps = 29;
    await sample(4);

    expect(strong.producerId()).toBe(original.id);
    expect(weak.producerId()).toBe(candidate.id);
    expect(strong.select).toHaveBeenCalledTimes(1);
    expect(originalOutput.budget).toBe(2_000_000);
    expect(candidateOutput.budget).toBe(500_000);
  });

  it("keeps unequal rate owners through scene changes until native demand recovers", async () => {
    const strong = member(), weak = member();
    await sample(4);
    const [original, originalOutput] = [...producers][0];
    weak.demand.budget = 500_000;
    await sample(3);
    const [lower] = [...producers][1];

    // A quiet scene fits both paths, but the shared encoder is still free to
    // consume the stronger child's allocation when motion returns.
    for (const bitrate of [250_000, 1_000_000, 250_000, 1_000_000]) {
      originalOutput.bitrate = bitrate;
      await sample(3);
      expect(weak.producerId()).toBe(lower.id);
      expect(strong.producerId()).toBe(original.id);
    }
    expect(producers.size).toBe(2);
    expect(weak.select).toHaveBeenCalledTimes(2);

    weak.demand.budget = 2_000_000;
    await sample(3);
    expect(weak.producerId()).toBe(original.id);
  });

  it("does not admit a new weak child to a quiet higher-rate producer", async () => {
    const strongA = member(), strongB = member();
    await sample(4);
    const [original, output] = [...producers][0];
    output.bitrate = 250_000;
    await sample(2);

    const weak = member(500_000);
    await sample(4);
    expect(strongA.producerId()).toBe(original.id);
    expect(strongB.producerId()).toBe(original.id);
    expect(weak.producerId()).not.toBe(original.id);
    expect(producers.size).toBe(2);
    expect([...producers.values()][1].budget).toBe(500_000);
  });

  it("keeps an existing weaker child's encoder when a stronger child joins", async () => {
    const weakA = member(1_000_000), weakB = member(1_000_000);
    await sample(4);
    const [original, output] = [...producers][0];
    const strong = member(2_000_000);
    await sample(4);
    output.bitrate = 1_500_000;
    await sample(2);

    expect(weakA.producerId()).toBe(original.id);
    expect(weakB.producerId()).toBe(original.id);
    expect(strong.producerId()).not.toBe(original.id);
    expect(output.budget).toBe(1_000_000);
    expect(producers.size).toBe(2);
  });

  it.each(["rising newcomer", "falling incumbent"])("uses current demand for optional reuse with a %s", async (change) => {
    const first = member(1_000_000), second = member(2_000_000);
    await sample(4);
    const [[original, originalOutput], [candidate, candidateOutput]] = [...producers];
    originalOutput.fps = 27;
    if (change === "falling incumbent") {
      candidateOutput.reason = "bandwidth";
      first.demand.budget = 2_000_000;
      await sample(2);
      second.demand.budget = 1_000_000;
    } else first.demand.budget = 3_000_000;
    candidateOutput.fps = 30;
    candidateOutput.reason = "none";
    candidateOutput.bitrate = second.demand.budget + 100_000;
    await sample(4);

    expect(first.producerId()).toBe(original.id);
    expect(second.producerId()).toBe(candidate.id);
    expect(originalOutput.budget).toBe(first.demand.budget);
    expect(candidateOutput.budget).toBe(second.demand.budget);
    expect(producers.size).toBe(2);
  });

  it("shares a group's current demand while its previous budget is being reduced", async () => {
    const firstA = member(2_000_000), firstB = member(2_000_000);
    await sample(4);
    const [original, output] = [...producers][0];
    firstA.demand.budget = 1_000_000;
    firstB.demand.budget = 1_000_000;
    const second = member(1_000_000);
    await sample(4);

    expect(firstA.producerId()).toBe(original.id);
    expect(firstB.producerId()).toBe(original.id);
    expect(second.producerId()).toBe(original.id);
    expect(output.budget).toBe(1_000_000);
    expect(producers.size).toBe(1);
  });

  it.each(["preparation", "recovery frame"])("keeps a necessary downgrade through quiet output during %s", async (stage) => {
    const strong = member(), weak = member();
    await sample(4);
    const [original, originalOutput] = [...producers][0];
    let resume!: () => void;
    if (stage === "preparation") resume = holdNextProducerStart();
    else {
      const select = weak.select.getMockImplementation()!;
      weak.select.mockImplementationOnce((...args) => { resume = () => select(...args); });
    }
    weak.demand.budget = 500_000;
    await sample();
    const [candidate, candidateOutput] = [...producers][1];
    candidateOutput.width = 640; candidateOutput.height = 360;
    originalOutput.bitrate = 250_000;
    await sample(2);
    resume();
    await sample(2);

    expect(vi.mocked(BrowserEncodingProducer.prototype.dispose).mock.contexts).not.toContain(candidate);
    expect(weak.producerId()).toBe(candidate.id);
    expect(strong.producerId()).toBe(original.id);
    originalOutput.bitrate = 1_000_000;
    await sample(3);
    expect(producers.size).toBe(2);
    expect(weak.producerId()).toBe(candidate.id);
    expect(weak.fatal).not.toHaveBeenCalled();
  });

  it.each(["demand recovers", "stronger sibling leaves"])("retires an unnecessary downgrade when %s", async (change) => {
    const strong = member(), weakA = member(), weakB = member();
    await sample(4);
    const [original] = [...producers][0];
    const ready = holdNextProducerStart();
    weakA.demand.budget = 500_000;
    weakB.demand.budget = 500_000;
    await sample();
    const [candidate] = [...producers][1];
    if (change === "demand recovers") {
      weakA.demand.budget = 2_000_000;
      weakB.demand.budget = 2_000_000;
    } else strong.handle.dispose();
    await sample(2);
    ready();
    await sample(2);

    expect(vi.mocked(BrowserEncodingProducer.prototype.dispose).mock.contexts).toEqual([candidate]);
    expect(weakA.producerId()).toBe(original.id);
    expect(weakB.producerId()).toBe(original.id);
    expect(producers.size).toBe(2);
    expect(producers.get(original)!.budget).toBe(weakA.demand.budget);
  });

  it("replans a waiting child when another member raises a quiet producer's budget", async () => {
    const ready = holdNextProducerStart();
    const strong = member(), weak = member();
    await sample();
    weak.handle.setPaused(true);
    const [original, output] = [...producers][0];
    output.bitrate = 250_000;
    strong.demand.budget = 4_000_000;
    ready();
    await sample(3);
    expect(output.budget).toBe(4_000_000);
    expect(weak.select).not.toHaveBeenCalled();

    weak.handle.setPaused(false);
    await sample(4);
    expect(weak.producerId()).not.toBe(original.id);
    expect(weak.producerId()).toBe([...producers.keys()][1].id);
    expect(weak.select).toHaveBeenCalledTimes(1);
    expect(strong.producerId()).toBe(original.id);
  });

  it.each([
    { currentFps: 30, candidateFps: 32, improves: false },
    { currentFps: 20, candidateFps: 30, improves: true },
  ])("compares $currentFps to $candidateFps fps within the Host ceiling", async ({ currentFps, candidateFps, improves }) => {
    const strong = member(), weak = member();
    await sample(4);
    const [original, originalOutput] = [...producers][0];
    weak.demand.budget = 500_000;
    await sample(3);
    const [candidate, candidateOutput] = [...producers][1];
    expect(strong.producerId()).toBe(original.id);
    expect(weak.producerId()).toBe(candidate.id);

    originalOutput.fps = currentFps;
    candidateOutput.fps = candidateFps;
    weak.demand.budget = 2_000_000;
    await sample(4);

    const selected = improves ? candidate : original;
    expect(strong.producerId()).toBe(selected.id);
    expect(weak.producerId()).toBe(selected.id);
    expect(strong.select).toHaveBeenCalledTimes(improves ? 2 : 1);
    expect(weak.select).toHaveBeenCalledTimes(improves ? 2 : 3);
    expect(vi.mocked(BrowserEncodingProducer.prototype.dispose).mock.contexts)
      .toEqual([improves ? original : candidate]);
  });

  it.each([
    { change: "frame rate", output: { fps: 10 } },
    { change: "dimensions", output: { width: 1280, height: 720 } },
    { change: "bitrate", output: { bitrate: 3_000_000 } },
    { change: "native limitation", output: { reason: "bandwidth" } },
  ])("rechecks a pending improvement's $change before selection", async ({ output }) => {
    const strong = member(), weak = member();
    await sample(4);
    const [original, originalOutput] = [...producers][0];
    weak.demand.budget = 500_000;
    await sample(3);
    const [candidate, candidateOutput] = [...producers][1];

    originalOutput.fps = 20;
    weak.demand.budget = 2_000_000;
    await sample();
    expect(candidateOutput.budget).toBe(2_000_000);
    expect(strong.producerId()).toBe(original.id);
    expect(weak.producerId()).toBe(candidate.id);

    Object.assign(candidateOutput, output);
    await sample();
    expect(strong.producerId()).toBe(original.id);
    expect(strong.select).toHaveBeenCalledTimes(1);
    expect(weak.fatal).not.toHaveBeenCalled();
  });

  it.each(["key dimensions", "quiet current", "unknown current", "sampled limitation", "budget", "target demand", "profile"])(
    "rejects an optional handoff when %s changes while waiting for its key", async (change) => {
      const strong = member(), weak = member();
      await sample(4);
      const [original, originalOutput] = [...producers][0];
      weak.demand.budget = 500_000;
      await sample(3);
      const [candidate, candidateOutput] = [...producers][1];
      let accept!: (metadata: RTCEncodedVideoFrameMetadata) => boolean;
      strong.select.mockImplementationOnce((_id, _key, _commit, validate) => { accept = validate; });
      originalOutput.fps = 20;
      weak.demand.budget = 2_000_000;
      await sample(2);
      expect(accept).toBeDefined();
      expect(strong.producerId()).toBe(original.id);

      if (change === "sampled limitation") { candidateOutput.reason = "bandwidth"; await sample(); }
      if (change === "quiet current") { originalOutput.fps = 0; await sample(); }
      if (change === "unknown current") {
        vi.spyOn(original, "report").mockResolvedValueOnce(new Map() as unknown as RTCStatsReport);
        await sample();
      }
      if (change === "budget") { strong.demand.budget = 500_000; await sample(); }
      if (change === "target demand") { weak.demand.budget = 500_000; await sample(); }
      if (change === "profile") await strong.handle.updateProfile({ ...profile, resolution: { width: 1280, height: 720 } });
      const key = ["key dimensions", "quiet current", "unknown current"].includes(change)
        ? { width: 960, height: 540 } : { width: 1920, height: 1080 };
      expect(accept(key)).toBe(false);
      // No pending reference may keep a rejected producer alive after its real
      // user leaves, nor may the healthy current producer have been retired.
      weak.handle.dispose();
      expect(vi.mocked(BrowserEncodingProducer.prototype.dispose).mock.contexts).toEqual([candidate]);
      expect(strong.producerId()).toBe(original.id);
      expect(strong.fatal).not.toHaveBeenCalled();
    });

  it("accepts a necessary lower-resolution handoff at the recovery frame", async () => {
    const strong = member(), weak = member();
    await sample(4);
    const original = [...producers.keys()][0]!;
    let accept!: (metadata: RTCEncodedVideoFrameMetadata) => boolean, commit!: () => void;
    weak.select.mockImplementationOnce((_id, _key, selected, validate) => { accept = validate; commit = selected; });
    weak.demand.budget = 500_000;
    await sample(3);
    expect(accept({ width: 320, height: 180 })).toBe(true);
    commit();
    expect(strong.producerId()).toBe(original.id);
    expect(original.dispose).not.toHaveBeenCalled();
    expect(weak.fatal).not.toHaveBeenCalled();
  });

  it("retains the owner of an accepted recovery frame until its write completes", async () => {
    const strong = member(), weak = member();
    await sample(4);
    const [, originalOutput] = [...producers][0];
    weak.demand.budget = 500_000;
    await sample(3);
    const [candidate] = [...producers][1];
    const select = strong.select.getMockImplementation()!;
    let complete!: () => void;
    strong.select.mockImplementationOnce((id, key, selected, accept) => select(id, key, () => {
      complete = selected;
      strong.cancelSelection.mockReturnValue(false);
    }, accept));
    originalOutput.fps = 20;
    weak.demand.budget = 2_000_000;
    await sample(2);
    expect(complete).toBeDefined();
    weak.demand.budget = 500_000;
    await sample(2);
    weak.handle.dispose();
    expect(vi.mocked(BrowserEncodingProducer.prototype.dispose).mock.contexts).not.toContain(candidate);
    complete();
    expect(strong.producerId()).toBe(candidate.id);
    // Once the accepted handoff finishes and no sibling remains, the lone member
    // returns to ordinary passthrough and disposes the shared producer.
    await sample(2);
    expect(strong.producerId()).toBeNull();
    expect(vi.mocked(BrowserEncodingProducer.prototype.dispose).mock.contexts).toContain(candidate);
    expect(strong.select).toHaveBeenCalledTimes(2);
    expect(strong.fatal).not.toHaveBeenCalled();
  });

  it("starts protection at committed output, ignoring retired selection callbacks", async () => {
    const begin = vi.spyOn(BrowserEncodingProducer.prototype, "beginOutput");
    const first = member(), second = member();
    let selected: (() => void) | undefined;
    first.select.mockImplementation((_id, _requestKey, commit) => { selected = commit; });
    second.select.mockImplementation(() => undefined);
    await sample(3);
    expect(selected).toBeDefined();
    expect(begin).not.toHaveBeenCalled();
    selected!();
    expect(begin).toHaveBeenCalledOnce();

    const late = member();
    let retired: (() => void) | undefined;
    late.select.mockImplementation((_id, _requestKey, commit) => { retired = commit; });
    await sample(2);
    expect(retired).toBeDefined();
    late.handle.dispose();
    retired!();
    expect(begin).toHaveBeenCalledOnce();
  });

  it("rechecks a ready handoff after applying a falling budget, without another stats tick", async () => {
    const strong = member(), weak = member();
    await sample(4);
    const original = [...producers.keys()][0]!;
    const ready = holdNextProducerStart();
    weak.demand.budget = 500_000;
    await sample();
    const candidate = [...producers.keys()][1]!;
    let complete!: () => void;
    vi.mocked(candidate.update).mockImplementationOnce(async (_profile, budget) => {
      await new Promise<void>((resolve) => { complete = resolve; });
      producers.get(candidate)!.budget = budget;
    });
    weak.demand.budget = 100_000;
    await sample();
    ready();
    await vi.advanceTimersByTimeAsync(0);
    expect(candidate.update).toHaveBeenCalledWith(profile, 100_000);
    expect(weak.producerId()).toBe(original.id);
    complete();
    await vi.advanceTimersByTimeAsync(0);
    expect(weak.producerId()).toBe(candidate.id);
    expect(strong.producerId()).toBe(original.id);
    expect(producers.get(original)!.budget).toBe(2_000_000);
  });

  it.each(["failed", "retired"])("does not install a %s budget update's candidate", async (outcome) => {
    member();
    const weak = member();
    await sample(4);
    const ready = holdNextProducerStart();
    weak.demand.budget = 500_000;
    await sample();
    const candidate = [...producers.keys()][1]!;
    let resolve!: () => void, reject!: (error: Error) => void;
    vi.mocked(candidate.update).mockImplementationOnce(() => new Promise<void>((yes, no) => { resolve = yes; reject = no; }));
    weak.demand.budget = 100_000;
    await sample();
    ready();
    await vi.advanceTimersByTimeAsync(0);
    const selections = weak.select.mock.calls.length;
    if (outcome === "retired") { weak.handle.dispose(); resolve(); }
    else reject(new Error("encoder settings failed"));
    await vi.advanceTimersByTimeAsync(0);
    expect(weak.select).toHaveBeenCalledTimes(selections);
    expect(weak.fatal).not.toHaveBeenCalled();
  });
});
