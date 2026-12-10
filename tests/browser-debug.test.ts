import { afterEach, describe, expect, it, vi } from "vitest";
import { gunzipSync } from "node:zlib";

vi.mock("../src/client/lib/download", () => ({ downloadBlob: vi.fn() }));

function browser(search = "?debug=1") {
  const page = Object.assign(new EventTarget(), {
    location: new URL(`https://private.example/r/1234${search}#v=private-grant`),
    setTimeout: globalThis.setTimeout, clearTimeout: globalThis.clearTimeout,
    setInterval: globalThis.setInterval, clearInterval: globalThis.clearInterval,
  }) as unknown as Window;
  vi.stubGlobal("window", page);
  vi.stubGlobal("document", { visibilityState: "visible" });
  vi.stubGlobal("navigator", { userAgent: "test-browser", language: "en", onLine: true });
  vi.spyOn(console, "info").mockImplementation(() => undefined);
  return page;
}

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  vi.resetModules();
});

describe("opt-in Browser diagnostics", () => {
  it("exports UTC+8 timestamps and download filenames for the same epoch instants", async () => {
    const started = Date.UTC(2026, 0, 1, 15, 59, 59, 123);
    const first = started + 1_000;
    const last = first + 1_000;
    const captured = last + 1_000;
    vi.useFakeTimers();
    vi.setSystemTime(started);
    browser();
    const { debugEvent, downloadBrowserDebug } = await import("../src/client/lib/debug");
    const { downloadBlob } = await import("../src/client/lib/download");
    vi.setSystemTime(first);
    debugEvent("app", "first");
    vi.setSystemTime(last);
    debugEvent("app", "last");
    vi.setSystemTime(captured);
    await downloadBrowserDebug();

    expect(downloadBlob).toHaveBeenCalledOnce();
    const [blob, filename] = vi.mocked(downloadBlob).mock.calls[0]!;
    const report = JSON.parse(await blob.text());
    const events = report.events.map((event: { at: string }) => event.at);
    const timestamps = [report.startedAt, ...events, report.history.firstAt, report.history.lastAt, report.capturedAt];
    expect(timestamps).toEqual([
      "2026-01-01T23:59:59.123+08:00",
      "2026-01-02T00:00:00.123+08:00",
      "2026-01-02T00:00:01.123+08:00",
      "2026-01-02T00:00:00.123+08:00",
      "2026-01-02T00:00:01.123+08:00",
      "2026-01-02T00:00:02.123+08:00",
    ]);
    expect(timestamps.map(Date.parse)).toEqual([started, first, last, first, last, captured]);
    expect(filename).toBe("piik-browser-2026-01-02T00-00-02-123+08-00.json");
  });

  it("redacts Agora credentials and media-path identifiers from signaling reports and console output", async () => {
    browser();
    const { debugEvent, exportBrowserDebug } = await import("../src/client/lib/debug");
    debugEvent("signal", "received", {
      generation: 1,
      message: {
        type: "sfu-config", connectionId: "sfu_connection_1", revision: 1,
        agora: {
          token: "private-token", channel: "private-channel", uid: 123456789, publisherUid: 987654321,
          codec: "h264", audienceLevel: 1,
          encryption: { secret: "private-secret", salt: "private-salt" },
        },
      },
    });
    const report = await exportBrowserDebug();
    expect(JSON.parse(report).events).toContainEqual(expect.objectContaining({
      details: {
        generation: 1,
        message: {
          type: "sfu-config", connectionId: "sfu_connection_1", revision: 1,
          agora: { codec: "h264", audienceLevel: 1, encryption: {} },
        },
      },
    }));
    for (const value of ["private-token", "private-channel", "private-secret", "private-salt", "123456789", "987654321"]) {
      expect(report).not.toContain(value);
      expect(JSON.stringify(vi.mocked(console.info).mock.calls)).not.toContain(value);
    }
  });

  it("uploads every five minutes, retries unacknowledged events, and keeps manual export complete", async () => {
    vi.useFakeTimers();
    browser();
    const { browserDebugSequence, debugEvent, exportBrowserDebug } = await import("../src/client/lib/debug");
    const { startDebugReportUploads } = await import("../src/client/lib/debug-report-upload");
    const requestTicket = vi.fn(() => true);
    const fetchReport = vi.fn<typeof fetch>()
      .mockResolvedValueOnce(new Response(null, { status: 503 }))
      .mockImplementation(async () => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetchReport);
    debugEvent("app", "prior-page");
    const uploads = startDebugReportUploads({
      role: "viewer", initialSequence: browserDebugSequence(), requestAutoTicket: requestTicket,
    })!;

    debugEvent("viewer", "begin", { viewerGrant: "secret-invitation" });
    await vi.advanceTimersByTimeAsync(299_999);
    expect(requestTicket).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(1);
    expect(requestTicket).toHaveBeenCalledOnce();
    await uploads.upload("first-ticket");

    await vi.advanceTimersByTimeAsync(300_000);
    await uploads.upload("second-ticket");
    debugEvent("viewer", "continued");
    await vi.advanceTimersByTimeAsync(300_000);
    await uploads.upload("third-ticket");

    const reports = await Promise.all(fetchReport.mock.calls.map(async ([path, init]) => {
      expect(path).toBe("/api/viewer-debug-report");
      const body = init!.body as Blob;
      const text = gunzipSync(new Uint8Array(await body.arrayBuffer())).toString();
      expect(text).not.toContain("secret-invitation");
      return JSON.parse(text).events.map((event: { event: string }) => event.event);
    }));
    expect(reports).toEqual([["begin"], ["begin", "rejected"], ["saved", "continued"]]);
    expect(JSON.parse(await exportBrowserDebug()).events.map((event: { event: string }) => event.event)).toContain("begin");
    uploads.dispose();
    await vi.advanceTimersByTimeAsync(300_000);
    expect(requestTicket).toHaveBeenCalledTimes(3);
    expect(fetchReport).toHaveBeenCalledTimes(3);
  });

  it("requests classified Host tokens every five minutes and posts deltas to /api/debug-report", async () => {
    vi.useFakeTimers();
    browser();
    const { browserDebugSequence, debugEvent } = await import("../src/client/lib/debug");
    const { startDebugReportUploads } = await import("../src/client/lib/debug-report-upload");
    const requestTicket = vi.fn(() => true);
    const fetchReport = vi.fn<typeof fetch>().mockImplementation(async () => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetchReport);
    debugEvent("app", "prior-page");
    const initialSequence = browserDebugSequence();
    const uploads = startDebugReportUploads({ role: "host", initialSequence, requestAutoTicket: requestTicket })!;
    debugEvent("host", "before-auto");

    await vi.advanceTimersByTimeAsync(299_999);
    expect(requestTicket).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(1);
    expect(requestTicket).toHaveBeenCalledOnce();
    await uploads.accept({ type: "debug-report-upload", uploadToken: "auto-token", role: "host", manual: false });
    expect(fetchReport).toHaveBeenCalledOnce();
    const [path, init] = fetchReport.mock.calls[0]!;
    expect(path).toBe("/api/debug-report");
    expect(new Headers(init!.headers).get("Authorization")).toBe("Bearer auto-token");
    expect(JSON.parse(gunzipSync(new Uint8Array(await (init!.body as Blob).arrayBuffer())).toString())
      .events.map((event: { event: string }) => event.event)).toEqual(["before-auto"]);

    debugEvent("host", "after-auto");
    await vi.advanceTimersByTimeAsync(300_000);
    expect(requestTicket).toHaveBeenCalledTimes(2);
    await uploads.accept({ type: "debug-report-upload", uploadToken: "auto-token-2", role: "host", manual: false });
    expect(fetchReport).toHaveBeenCalledTimes(2);
    expect(JSON.parse(gunzipSync(new Uint8Array(await (fetchReport.mock.calls[1]![1]!.body as Blob).arrayBuffer())).toString())
      .events.map((event: { event: string }) => event.event)).toEqual(["saved", "after-auto"]);
    uploads.dispose();
  });

  it("uploads the full retained history for a self-initiated manual report and parses the receipt", async () => {
    vi.useFakeTimers();
    browser();
    const { browserDebugSequence, debugEvent } = await import("../src/client/lib/debug");
    const { startDebugReportUploads } = await import("../src/client/lib/debug-report-upload");
    const filename = "viewer-manual-20260102T030405.678901234+0800-r9527-12.json.gz";
    const savedAt = "2026-01-01T19:04:05.678Z";
    const requestAuto = vi.fn(() => true);
    const requestManual = vi.fn(() => true);
    const fetchReport = vi.fn<typeof fetch>().mockImplementation(async () => new Response(JSON.stringify({
      role: "viewer", mode: "manual", filename, savedAt,
    }), { status: 200, headers: { "Content-Type": "application/json" } }));
    vi.stubGlobal("fetch", fetchReport);
    debugEvent("app", "before-uploader");
    const initialSequence = browserDebugSequence();
    const uploads = startDebugReportUploads({
      role: "viewer", initialSequence, requestAutoTicket: requestAuto, requestManualTicket: requestManual,
    })!;
    debugEvent("viewer", "after-uploader");

    const manual = uploads.requestManual();
    expect(requestManual).toHaveBeenCalledOnce();
    expect(uploads.manualCooldownSeconds()).toBe(60);
    await uploads.accept({ type: "debug-report-upload", uploadToken: "manual-token", role: "viewer", manual: true });
    expect(await manual).toEqual({ role: "viewer", filename, savedAt });
    expect(fetchReport).toHaveBeenCalledOnce();
    const [path, init] = fetchReport.mock.calls[0]!;
    expect(path).toBe("/api/debug-report");
    expect(new Headers(init!.headers).get("Authorization")).toBe("Bearer manual-token");
    const report = JSON.parse(gunzipSync(new Uint8Array(await (init!.body as Blob).arrayBuffer())).toString());
    // Manual self uploads are self-contained: history starts at sequence 1,
    // including events retained before the uploader was created.
    expect(report.events[0].sequence).toBe(1);
    expect(report.events.map((event: { event: string }) => event.event)).toEqual(
      expect.arrayContaining(["before-uploader", "after-uploader"]));

    // The manual file does not move the automatic delta cursor.
    await vi.advanceTimersByTimeAsync(300_000);
    expect(requestAuto).toHaveBeenCalledOnce();
    await uploads.accept({ type: "debug-report-upload", uploadToken: "auto-token", role: "viewer", manual: false });
    expect(fetchReport).toHaveBeenCalledTimes(2);
    expect(JSON.parse(gunzipSync(new Uint8Array(await (fetchReport.mock.calls[1]![1]!.body as Blob).arrayBuffer())).toString())
      .events.map((event: { event: string }) => event.event)).toEqual(
        ["after-uploader", "manual-token-requested", "saved"]);
    uploads.dispose();
  });

  it("times out an unanswered manual token request and mirrors the Server cooldown locally", async () => {
    vi.useFakeTimers();
    browser();
    const { startDebugReportUploads } = await import("../src/client/lib/debug-report-upload");
    const requestManual = vi.fn(() => true);
    const uploads = startDebugReportUploads({ role: "host", initialSequence: 0, requestManualTicket: requestManual })!;
    const manual = uploads.requestManual().then(() => null, error => error);
    expect(requestManual).toHaveBeenCalledOnce();
    expect(uploads.manualCooldownSeconds()).toBe(60);
    await vi.advanceTimersByTimeAsync(9_999);
    expect(uploads.manualCooldownSeconds()).toBe(51);
    await vi.advanceTimersByTimeAsync(1);
    expect(await manual).toMatchObject({ name: "DebugReportManualError", reason: "timeout" });
    expect(uploads.manualCooldownSeconds()).toBe(50);
    expect(await uploads.requestManual().then(() => null, error => error)).toMatchObject({ reason: "cooldown" });
    expect(requestManual).toHaveBeenCalledOnce();
    await vi.advanceTimersByTimeAsync(50_000);
    expect(uploads.manualCooldownSeconds()).toBe(0);
    uploads.dispose();
  });

  it("rejects a failed manual upload without moving the automatic delta cursor", async () => {
    browser();
    const { startDebugReportUploads } = await import("../src/client/lib/debug-report-upload");
    const requestManual = vi.fn(() => true);
    const fetchReport = vi.fn<typeof fetch>().mockImplementation(async () => new Response(null, { status: 503 }));
    vi.stubGlobal("fetch", fetchReport);
    const uploads = startDebugReportUploads({ role: "host", initialSequence: 0, requestManualTicket: requestManual })!;
    const manual = uploads.requestManual().then(() => null, error => error);
    await uploads.accept({ type: "debug-report-upload", uploadToken: "manual-token", role: "host", manual: true });
    expect(await manual).toMatchObject({ reason: "upload-failed" });
    uploads.dispose();
  });

  it("keeps host-requested Viewer uploads on the legacy endpoint and reports failures", async () => {
    browser();
    const { browserDebugSequence, debugEvent } = await import("../src/client/lib/debug");
    const { startDebugReportUploads } = await import("../src/client/lib/debug-report-upload");
    const sendFailure = vi.fn();
    const fetchReport = vi.fn<typeof fetch>()
      .mockResolvedValueOnce(new Response(null, { status: 204 }))
      .mockResolvedValueOnce(new Response(null, { status: 503 }));
    vi.stubGlobal("fetch", fetchReport);
    debugEvent("viewer", "before-manual");
    const uploads = startDebugReportUploads({
      role: "viewer", initialSequence: browserDebugSequence(), sendFailure,
    })!;
    await uploads.uploadManual("round-one", "legacy-token");
    expect(fetchReport.mock.calls[0]![0]).toBe("/api/viewer-debug-report");
    expect(new Headers(fetchReport.mock.calls[0]![1]!.headers).get("Authorization")).toBe("Bearer legacy-token");
    expect(sendFailure).not.toHaveBeenCalled();
    await uploads.uploadManual("round-two", "legacy-token-2");
    expect(sendFailure).toHaveBeenCalledWith("round-two", "upload-failed");
    uploads.dispose();
  });

  it("keeps automatic reports out of a support session and uploads manually on demand", async () => {
    vi.useFakeTimers();
    browser("?debug=0");
    const { browserDebugSequence, debugEvent } = await import("../src/client/lib/debug");
    const { startDebugReportUploads } = await import("../src/client/lib/debug-report-upload");
    const requestAuto = vi.fn();
    const filename = "viewer-manual-20260102T030405.678901234+0800-r9527-13.json.gz";
    const savedAt = "2026-01-01T19:04:05.678Z";
    const fetchReport = vi.fn<typeof fetch>().mockImplementation(async () => new Response(JSON.stringify({
      role: "viewer", filename, savedAt,
    }), { status: 200, headers: { "Content-Type": "application/json" } }));
    vi.stubGlobal("fetch", fetchReport);
    const requestManual = vi.fn(() => true);
    const uploads = startDebugReportUploads({
      role: "viewer", initialSequence: browserDebugSequence(), requestAutoTicket: requestAuto,
      requestManualTicket: requestManual,
    })!;
    expect(uploads).not.toBeNull();
    await vi.advanceTimersByTimeAsync(300_000);
    expect(requestAuto).not.toHaveBeenCalled();

    debugEvent("viewer", "support-event", { connectionId: "support-connection", address: "192.0.2.1" });
    const manual = uploads.requestManual();
    await uploads.accept({ type: "debug-report-upload", uploadToken: "support-token", role: "viewer", manual: true });
    expect(await manual).toEqual({ role: "viewer", filename, savedAt });
    const [path, init] = fetchReport.mock.calls[0]!;
    expect(path).toBe("/api/debug-report");
    expect(new Headers(init!.headers).get("Authorization")).toBe("Bearer support-token");
    const report = JSON.parse(gunzipSync(new Uint8Array(await (init!.body as Blob).arrayBuffer())).toString());
    expect(report.diagnostics).toEqual({ level: "support" });
    expect(report.events).toContainEqual(expect.objectContaining({
      event: "support-event", details: { connectionId: "support-connection" },
    }));
    expect(JSON.stringify(report)).not.toContain("192.0.2.1");
    expect(console.info).not.toHaveBeenCalled();
    uploads.dispose();
  });

  it("exports numeric long-frame attribution and only measures callback gaps within one visible interval", async () => {
    const page = browser();
    const doc = Object.assign(new EventTarget(), { visibilityState: "visible" });
    vi.stubGlobal("document", doc);
    const request = vi.fn<(callback: FrameRequestCallback) => number>(() => 1);
    const cancel = vi.fn();
    Object.assign(page, { requestAnimationFrame: request, cancelAnimationFrame: cancel });
    const disconnect = vi.fn(), observe = vi.fn();
    vi.stubGlobal("PerformanceObserver", class {
      static supportedEntryTypes = ["long-animation-frame"];
      observe = observe;
      disconnect = disconnect;
      takeRecords = () => [{ startTime: 25, duration: 85, styleAndLayoutStart: 99, layoutDuration: 0,
        scripts: [{ duration: 60, sourceURL: "private-script-path" }] }];
    });
    const debug = await import("../src/client/lib/debug");
    const release = debug.installBrowserDebug();
    const tick = (time: number) => request.mock.calls.at(-1)![0](time);
    tick(20);
    tick(90);
    doc.visibilityState = "hidden";
    doc.dispatchEvent(new Event("visibilitychange"));
    doc.visibilityState = "visible";
    doc.dispatchEvent(new Event("visibilitychange"));
    tick(700);
    const report = JSON.parse(await debug.exportBrowserDebug());
    const samples = report.events.filter((entry: { scope: string }) => entry.scope === "performance");
    expect(samples.map((entry: { details: object }) => entry.details)).toEqual([
      { startElapsedMs: expect.any(Number), durationMs: 70 },
      { startElapsedMs: expect.any(Number), durationMs: 85, attributedScripts: 1, attributedScriptMs: 60,
        styleAndLayoutStartElapsedMs: expect.any(Number), styleDurationMs: null, layoutDurationMs: 0 },
    ]);
    release?.();
    expect(cancel).toHaveBeenCalledTimes(2);
    expect(disconnect).toHaveBeenCalledOnce();
    expect(observe).toHaveBeenCalledWith({ type: "long-animation-frame" });
    expect(JSON.parse(await debug.exportBrowserDebug()).events).toHaveLength(report.events.length);
  });

  it("records native video frame counters while retaining track facts when statistics are unavailable", async () => {
    browser();
    const debug = await import("../src/client/lib/debug");
    const { debugTrack } = await import("../src/client/lib/debug-webrtc");
    const nativeStats = Object.create({
      get deliveredFrames() { return 40; },
      get discardedFrames() { return 2; },
      get totalFrames() { return 42; },
    });
    for (const [id, stats] of [["source", nativeStats], ["unsupported", undefined], ["unavailable", null]] as const) {
      const track = { id, kind: "video", readyState: "live", enabled: true, muted: false, contentHint: "motion",
        getSettings: () => ({ width: 1920, height: 1080, frameRate: 30 }), getConstraints: () => ({}) };
      if (stats !== undefined) Object.defineProperty(track, "stats", { get: () => stats });
      debugTrack(track as unknown as MediaStreamTrack, { senderTrackId: "generated-track" });
    }
    const exported = await debug.exportBrowserDebug();
    const tracks = JSON.parse(exported).events.map((event: { details: object }) => event.details);
    expect(tracks).toEqual([
      expect.objectContaining({ trackId: "source", senderTrackId: "generated-track",
        videoFrameStats: { deliveredFrames: 40, discardedFrames: 2, totalFrames: 42 } }),
      expect.objectContaining({ trackId: "unsupported", senderTrackId: "generated-track", enabled: true,
        settings: { width: 1920, height: 1080, frameRate: 30 } }),
      expect.objectContaining({ trackId: "unavailable", senderTrackId: "generated-track", enabled: true,
        settings: { width: 1920, height: 1080, frameRate: 30 } }),
    ]);
    expect(tracks[1]).not.toHaveProperty("videoFrameStats");
    expect(tracks[2]).not.toHaveProperty("videoFrameStats");
  });

  it("exports validated Native capture failure codes through the existing event recorder", async () => {
    browser();
    const debug = await import("../src/client/lib/debug");
    const { nativeEventSchema } = await import("../src/client/native/wire");
    const ended = { version: 10, type: "share-ended", shareId: "share_123456", failed: true,
      failure: { stage: "windows-runtime", hresult: "0x887a0005", exitCode: 2 } };
    debug.debugEvent("native", "event", nativeEventSchema.parse(ended));
    const report = JSON.parse(await debug.exportBrowserDebug());
    expect(report.events).toContainEqual(expect.objectContaining({ scope: "native", event: "event", details: ended }));
    for (const failure of [{ ...ended.failure, detail: "private" }, { ...ended.failure, stage: "private/path" },
      { ...ended.failure, hresult: "private" }, { ...ended.failure, exitCode: 2.5 }]) {
      expect(nativeEventSchema.safeParse({ ...ended, failure }).success).toBe(false);
    }
    expect(nativeEventSchema.safeParse({ ...ended, failed: false }).success).toBe(false);
    expect(nativeEventSchema.safeParse({ ...ended, failed: false, failure: undefined }).success).toBe(true);
  });

  it("distinguishes Host input failure from a local stalled queue without exporting input authority or text", async () => {
    browser();
    const debug = await import("../src/client/lib/debug");
    const { RemoteInputSession } = await import("../src/client/remote-control/input-session");
    class Channel extends EventTarget {
      readyState = "open";
      bufferedAmount = 0;
      sent: Record<string, unknown>[] = [];
      send(data: string) { this.sent.push(JSON.parse(data)); }
      close() { this.readyState = "closed"; }
      receive(data: object) { this.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(data) })); }
    }
    const channel = new Channel();
    const session = new RemoteInputSession(channel as unknown as RTCDataChannel, () => {});
    const grant = "b".repeat(64);
    const activate = () => {
      channel.receive({ platform: "windows", mode: "room", state: "ready" });
      session.request();
      const intent = channel.sent.at(-1)!.intent;
      channel.receive({ platform: "windows", mode: "room", state: "active", grant, intent });
      return intent;
    };
    const first = activate();
    channel.receive({ platform: "windows", mode: "room", state: "failed", intent: first });
    expect(session.state?.state).toBe("failed");
    const second = activate();
    channel.bufferedAmount = 8193;
    session.input({ type: "text", text: "private input content" });
    expect(session.state?.state).toBe("failed");
    expect(channel.readyState).toBe("closed");
    const exported = await debug.exportBrowserDebug();
    const report = JSON.parse(exported);
    expect(report.events).toEqual([
      expect.objectContaining({ scope: "remote-input", event: "host-failed", details: { previousState: "active", mode: "room" } }),
      expect.objectContaining({ scope: "remote-input", event: "send-failed", details: expect.objectContaining({ state: "active", readyState: "open", bufferedAmount: 8193 }) }),
    ]);
    for (const value of [grant, first, second, "private input content"]) expect(exported).not.toContain(value);
    session.dispose();
  });

  it("collects current preview receive and playback evidence only at export, until owner retirement", async () => {
    browser();
    const debug = await import("../src/client/lib/debug");
    const rtc = await import("../src/client/lib/debug-webrtc");
    let decoded = 0;
    const connection = Object.assign(new EventTarget(), {
      connectionState: "connected", getSenders: () => [], getReceivers: () => [],
      getStats: vi.fn(async () => new Map([["video", {
        id: "video", type: "inbound-rtp", bytesReceived: 1234, framesDecoded: decoded,
      }]])),
    });
    const releaseConnection = rtc.observeDebugConnection(connection as unknown as RTCPeerConnection,
      { role: "native-preview", generation: 3 });
    const releasePlayback = rtc.observeDebugPlayback({
      videoWidth: 854, videoHeight: 480, readyState: 4, paused: false, ended: false,
      getVideoPlaybackQuality: () => ({ totalVideoFrames: 7, droppedVideoFrames: 1 }),
    } as unknown as HTMLVideoElement, { role: "host-preview", generation: 3 });
    expect(connection.getStats).not.toHaveBeenCalled();
    decoded = 8;
    const report = JSON.parse(await debug.exportBrowserDebug());
    expect(report.partial).toBe(false);
    expect(report.events).toContainEqual(expect.objectContaining({ event: "stats", details: expect.objectContaining({
      role: "native-preview", generation: 3,
      stats: [expect.objectContaining({ framesDecoded: 8, bytesReceived: 1234 })],
    }) }));
    expect(report.events).toContainEqual(expect.objectContaining({ event: "snapshot", details: expect.objectContaining({
      role: "host-preview", generation: 3, width: 854, height: 480, totalVideoFrames: 7, droppedVideoFrames: 1,
    }) }));
    connection.connectionState = "closed";
    releaseConnection(); // Browser close() need not dispatch a state-change event.
    releasePlayback();
    const retired = JSON.parse(await debug.exportBrowserDebug());
    expect(retired.events.filter((event: { event: string }) => event.event === "stats" || event.event === "snapshot")).toHaveLength(2);
    expect(connection.getStats).toHaveBeenCalledOnce();
  });

  it("bounds a stalled export snapshot without changing its media owner", async () => {
    browser();
    vi.useFakeTimers();
    const debug = await import("../src/client/lib/debug");
    const release = debug.registerDebugCollector("preview", () => new Promise(() => {}));
    const exporting = debug.exportBrowserDebug();
    await vi.advanceTimersByTimeAsync(1_000);
    const report = JSON.parse(await exporting);
    expect(report.partial).toBe(true);
    expect(report.collectorErrors).toContainEqual(expect.objectContaining({ collector: "preview" }));
    release();
    expect(vi.getTimerCount()).toBe(0);
  });

  it("keeps explicit diagnostics through room and App entry without copying source credentials", async () => {
    const page = browser("?debug=1&token=source-secret");
    const { withBrowserDebug } = await import("../src/client/lib/debug");
    const { clientLaunchURL, roomRouteForExplicitEntry, readViewerRoute } = await import("../src/client/lib/session");
    const launched = new URL(clientLaunchURL(
      "https://site.example/?existing=1#client-access=target-capability&piik-client=1",
      { lang: "en", vis: false, theme: "light" },
    ));
    expect(launched.origin).toBe("https://site.example");
    expect(launched.search).toBe("?existing=1&debug=1");
    expect(new URLSearchParams(launched.hash.slice(1)).get("client-access")).toBe("target-capability");
    expect(launched.href).not.toContain("source-secret");
    expect(new URL(clientLaunchURL("https://site.example/",
      { lang: "en", vis: false, theme: "light" }, false)).search).toBe("");
    expect(new URL(clientLaunchURL("https://site.example/",
      { lang: "en", vis: false, theme: "light" }, true)).search).toBe("?debug=1");
    expect(roomRouteForExplicitEntry("5678")).toBe("https://private.example/r/5678?debug=1");
    expect(withBrowserDebug("/join")).toBe("https://private.example/join?debug=1");
    const replaceState = vi.fn();
    Object.assign(page, { history: { state: null, replaceState } });
    const grant = `${"a".repeat(21)}A`;
    page.location.hash = `#v=${grant}`;
    expect(readViewerRoute()?.viewerGrant).toBe(grant);
    // Consuming the invitation removes its credential and unrelated query
    // parameters while keeping diagnostics enabled for a later reload.
    expect(replaceState).toHaveBeenCalledWith(null, "", "https://private.example/r/1234?debug=1");
  });

  it("records a compact RTC summary instead of full statistics in support", async () => {
    browser("");
    const debug = await import("../src/client/lib/debug");
    const rtc = await import("../src/client/lib/debug-webrtc");
    const connection = Object.assign(new EventTarget(), {
      connectionState: "connected", getSenders: () => [], getReceivers: () => [],
      getStats: vi.fn(async () => new Map<string, object>()),
    });
    const report = new Map<string, object>([
      ["video-in", {
        id: "video-in", type: "inbound-rtp", kind: "video", framesDecoded: 100,
        framesPerSecond: 30, framesDropped: 2, freezeCount: 1, bytesReceived: 1024,
        address: "192.0.2.5",
      }],
      ["video-out", {
        id: "video-out", type: "outbound-rtp", kind: "video", framesEncoded: 200,
        framesPerSecond: 30, qualityLimitationReason: "none", targetBitrate: 2_000_000,
      }],
      ["transport", {
        id: "transport", type: "transport", dtlsState: "connected", bytesSent: 1, bytesReceived: 2,
      }],
    ]);
    rtc.observeDebugConnection(connection as unknown as RTCPeerConnection, { role: "viewer", connectionId: "c1" });
    rtc.debugRtcStats(connection as unknown as RTCPeerConnection, report as unknown as RTCStatsReport);
    const captured = await debug.collectBrowserDebug();
    const summary = captured.events.find((event) => event.scope === "webrtc" && event.event === "summary");
    expect(summary?.details).toMatchObject({
      connectionId: "c1",
      inbound: { framesDecoded: 100, framesPerSecond: 30, framesDropped: 2, freezeCount: 1 },
      outbound: { framesEncoded: 200, framesPerSecond: 30, qualityLimitationReason: "none", targetBitrate: 2_000_000 },
      transport: { dtlsState: "connected", bytesSent: 1, bytesReceived: 2 },
    });
    expect(JSON.stringify(captured.events)).not.toContain("192.0.2.5");
    expect(captured.events.some((event) => event.event === "stats")).toBe(false);
  });

  it("keeps a bounded support history without the explicit debug flag", async () => {
    const page = browser("");
    const debug = await import("../src/client/lib/debug");
    expect(debug.browserDiagnosticsLevel).toBe("support");
    expect(debug.withBrowserDebug("/join")).toBe("/join");
    expect(debug.installBrowserDebug()).toBeUndefined();
    const release = debug.installBrowserDiagnostics();
    debug.debugEvent("capture", "requested", {
      resolution: "1080p", address: "192.0.2.1", url: "https://example.test/x?token=secret",
    });
    debug.debugEvent("signal", "sent", { message: { type: "offer", sdp: "v=0" } });
    debug.debugError("capture", "failed", new Error("support detail"));
    expect(console.info).not.toHaveBeenCalled();
    expect(page.__PIIK_DEBUG__).toBeUndefined();

    const report = await debug.collectBrowserDebug();
    expect(report.diagnostics).toEqual({ level: "support" });
    expect(report.history.maxEvents).toBe(2_048);
    expect(report.events.find((event) => event.scope === "app" && event.event === "loaded")?.details)
      .toMatchObject({ level: "support" });
    expect(report.events.find((event) => event.scope === "capture" && event.event === "requested")?.details)
      .toEqual({ resolution: "1080p" });
    expect(report.events.some((event) => event.scope === "signal")).toBe(false);
    expect(report.events.find((event) => event.scope === "capture" && event.event === "failed")?.details)
      .toMatchObject({ error: { message: "support detail" } });
    release?.();
  });

  it("bounds the support history and retains only its most recent events", async () => {
    browser("");
    const debug = await import("../src/client/lib/debug");
    for (let revision = 0; revision < 2_100; revision++) debug.debugEvent("app", "tick", { revision });
    const report = await debug.collectBrowserDebug();
    expect(report.events).toHaveLength(2_048);
    expect(report.events[0]!.sequence).toBe(report.history.firstSequence);
    expect(report.events.at(-1)!.details.revision).toBe(2_099);
    expect(report.partial).toBe(true);
  });

  it("retains error causes, stacks and technical context while removing credentials and media", async () => {
    const page = browser();
    const debug = await import("../src/client/lib/debug");
    const cleanup = debug.installBrowserDebug();
    const error = new Error('Encoding failed: {"password":"secret-password"}', {
      cause: new Error("fetch https://user:secret-auth@example.test/api?token=secret-query#secret-fragment failed; Bearer secret-bearer"),
    });
    debug.debugError("capture", "failed", error, {
      connectionId: "connection-123", address: "192.0.2.1", requested: { width: 1920, fps: 60 },
      hostToken: "secret-host", nested: { icePwd: "secret-ice", cookie: "secret-cookie", sdp: "secret-sdp", remoteSdp: "secret-remote-sdp" },
      data: "secret-pixels", payload: "secret-audio",
      roomInteraction: { payload: { kind: "chat", text: "private-chat-contents" } },
      viewerGrant: "secret-grant", passwordHash: "secret-hash",
      transportError: "piik-client-v10.secret-capability Basic secret-basic\nCookie: session=secret-session; refresh=secret-refresh",
    });
    const report = await page.__PIIK_DEBUG__!.export();
    for (const secret of ["secret-password", "secret-auth", "secret-query", "secret-fragment", "secret-bearer",
      "secret-host", "secret-ice", "secret-cookie", "secret-sdp", "secret-remote-sdp", "secret-pixels", "secret-audio", "private-grant",
      "secret-grant", "secret-hash", "secret-capability", "secret-basic", "secret-session", "secret-refresh", "private-chat-contents"])
      expect(report).not.toContain(secret);
    for (const useful of ["Encoding failed", "fetch", "stack", "cause", "connection-123", "192.0.2.1", "1920"])
      expect(report).toContain(useful);
    cleanup?.();
  });

  it("bounds history and reports eviction, truncation, retained range and collector failure", async () => {
    const page = browser();
    const debug = await import("../src/client/lib/debug");
    debug.installBrowserDebug();
    for (let revision = 0; revision < 8_300; revision++) debug.debugEvent("signal", "route", { revision });
    const saved = page.__PIIK_DEBUG__!.events();
    expect(saved).toHaveLength(8_192);
    saved[0]!.details.revision = -1;
    expect(page.__PIIK_DEBUG__!.events()[0]!.details.revision).toBe(108);
    // Exercise the byte limit separately from the event-count limit.
    for (let index = 0; index < 1_100; index++) debug.debugEvent("capture", "state", { message: "界".repeat(9_000) });
    debug.debugError("webrtc", "collector-failed", new Error("stats unavailable"), { collector: "getStats", connectionId: "edge" });
    const report = JSON.parse(await debug.exportBrowserDebug());
    expect(report.history.retainedBytes).toBeLessThanOrEqual(8 * 1024 * 1024);
    expect(report.history.retainedEvents).toBeLessThan(1_100);
    expect(report.history.evictedEvents).toBeGreaterThan(108);
    expect(report.history.truncatedEvents).toBe(1_100);
    expect(report.history.firstSequence).toBe(report.events[0].sequence);
    expect(report.history.lastAt).toBe(report.events.at(-1).at);
    expect(report.partial).toBe(true);
    expect(report.collectorErrors).toContainEqual(expect.objectContaining({ collector: "getStats", connectionId: "edge" }));
  });

  it("returns retained evidence when optional Browser metadata never completes", async () => {
    browser();
    vi.useFakeTimers();
    vi.stubGlobal("navigator", { userAgent: "known-browser", userAgentData: {
      getHighEntropyValues: () => new Promise(() => undefined),
    } });
    const debug = await import("../src/client/lib/debug");
    debug.debugEvent("capture", "active", { width: 1280 });
    const exporting = debug.exportBrowserDebug();
    await vi.advanceTimersByTimeAsync(1_000);
    const report = JSON.parse(await exporting);
    expect(report.environment.userAgent).toBe("known-browser");
    expect(report.events).toHaveLength(1);
    expect(report.partial).toBe(true);
    expect(report.collectorErrors[0].collector).toBe("environment");
    expect(vi.getTimerCount()).toBe(0);
  });

  it("correlates existing RTC samples and DTLS events without adding statistics polls", async () => {
    const page = browser();
    vi.useFakeTimers();
    const debug = await import("../src/client/lib/debug");
    const rtc = await import("../src/client/lib/debug-webrtc");
    debug.installBrowserDebug();
    const transport = Object.assign(new EventTarget(), { state: "connecting" });
    const connection = Object.assign(new EventTarget(), {
      connectionState: "connecting", iceConnectionState: "checking", iceGatheringState: "complete", signalingState: "stable",
      getSenders: () => [{ transport }], getReceivers: () => [], getStats: vi.fn(),
    });
    const peer = connection as unknown as RTCPeerConnection;
    rtc.observeDebugConnection(peer, { connectionId: "local-edge", role: "send" });
    transport.state = "connected";
    transport.dispatchEvent(new Event("statechange"));
    rtc.debugRtcStats(peer, new Map([
      ["video", { id: "video", type: "outbound-rtp", framesEncoded: 60, totalEncodeTime: 0.3 }],
      ["codec", { id: "codec", type: "codec", mimeType: "video/H264", sdpFmtpLine: "packetization-mode=1;profile-level-id=42e01f" }],
      ["private", { id: "private", type: "certificate", base64Certificate: "private-certificate" }],
    ]) as unknown as RTCStatsReport);
    await vi.advanceTimersByTimeAsync(5_000);
    expect(connection.getStats).not.toHaveBeenCalled();
    expect(vi.getTimerCount()).toBe(0);
    const history = page.__PIIK_DEBUG__!.events();
    expect(history.filter((event) => event.scope === "webrtc").every((event) => event.details.connectionId === "local-edge")).toBe(true);
    expect(history).toContainEqual(expect.objectContaining({ event: "dtls-state", details: expect.objectContaining({ state: "connected" }) }));
    const report = await debug.exportBrowserDebug();
    expect(report).toContain("framesEncoded");
    expect(report).toContain("packetization-mode=1;profile-level-id=42e01f");
    expect(report).not.toContain("private-certificate");
  });

  it("keeps selected ICE evidence when many interface pairs exceed the raw report limit", async () => {
    browser();
    const debug = await import("../src/client/lib/debug");
    const rtc = await import("../src/client/lib/debug-webrtc");
    const connection = Object.assign(new EventTarget(), { getSenders: () => [], getReceivers: () => [] });
    const peer = connection as unknown as RTCPeerConnection;
    rtc.observeDebugConnection(peer, { connectionId: "many-interfaces", role: "receive" });
    const records = new Map<string, object>();
    for (let index = 0; index < 70; index++) {
      records.set(`pair-${index}`, { type: "candidate-pair", state: "failed" });
    }
    records.set("chosen", { type: "candidate-pair", state: "succeeded",
      localCandidateId: "local", remoteCandidateId: "remote", requestsSent: 4, responsesReceived: 3 });
    records.set("local", { type: "local-candidate", candidateType: "host", protocol: "udp", address: "192.0.2.1" });
    records.set("remote", { type: "remote-candidate", candidateType: "srflx", foundation: "sp1", address: "192.0.2.2" });
    records.set("transport", { type: "transport", selectedCandidatePairId: "chosen" });
    rtc.debugRtcStats(peer, records as unknown as RTCStatsReport);
    const report = JSON.parse(await debug.exportBrowserDebug());
    const sample = report.events.find((entry: { event: string }) => entry.event === "stats");
    expect(report.partial).toBe(true);
    expect(sample.details.stats).toHaveLength(64);
    expect(sample.details.ice.pairs).toMatchObject({ total: 71, failed: 70, succeeded: 1 });
    expect(sample.details.ice.selected).toEqual([{
      state: "succeeded", dtlsState: null,
      localType: "host", remoteType: "srflx", protocol: "udp", addressFamily: "v4",
      natTraversalPath: "predicted",
      requestsSent: 4, responsesReceived: 3, currentRoundTripTime: null,
    }]);
    expect(JSON.stringify(sample.details.ice)).not.toContain("192.0.2.");
  });

  it("reports the selected address family without exporting candidate addresses", async () => {
    browser();
    const debug = await import("../src/client/lib/debug");
    const rtc = await import("../src/client/lib/debug-webrtc");
    const records = new Map<string, object>();
    // A crowded report bounds the raw stats array before the candidate records;
    // the connectivity summary must still describe every selected pair.
    for (let index = 0; index < 70; index++) {
      records.set(`filler-${index}`, { type: "candidate-pair", state: "failed" });
    }
    const pair = (name: string, local: string | null, remote: string | null) => {
      records.set(`${name}-pair`, { type: "candidate-pair", state: "succeeded",
        localCandidateId: `${name}-local`, remoteCandidateId: `${name}-remote` });
      records.set(`${name}-local`, { type: "local-candidate", candidateType: "host", protocol: "udp",
        ...(local === null ? {} : { address: local }) });
      records.set(`${name}-remote`, { type: "remote-candidate", candidateType: "srflx", foundation: "base",
        ...(remote === null ? {} : { address: remote }) });
      records.set(`${name}-transport`, { type: "transport", selectedCandidatePairId: `${name}-pair` });
    };
    pair("v6", "2001:db8::5", "203.0.113.9");
    pair("mdns", "hidden-host.local", "203.0.113.10");
    pair("missing", null, null);
    rtc.debugRtcReport({ connectionId: "address-families" }, records as unknown as RTCStatsReport);
    const exported = await debug.exportBrowserDebug();
    const sample = JSON.parse(exported).events
      .filter((entry: { event: string }) => entry.event === "stats").at(-1);
    expect(sample.details.ice.selected.map(
      (entry: { addressFamily: string | null }) => entry.addressFamily,
    )).toEqual(["v6", "v4", null]);
    for (const address of ["2001:db8::5", "203.0.113.9", "hidden-host.local", "203.0.113.10"]) {
      expect(exported).not.toContain(address);
    }
  });

  it("correlates actual Native request and response using their existing wire identity", async () => {
    const page = browser();
    const token = "x".repeat(43);
    class Socket extends EventTarget {
      static OPEN = 1; static CLOSING = 2;
      readyState = 1; protocol = `piik-client-v10.${token}`;
      constructor() { super(); queueMicrotask(() => this.dispatchEvent(new Event("open"))); }
      close() { this.readyState = 3; }
      send(raw: string) {
        const request = JSON.parse(raw);
        queueMicrotask(() => this.dispatchEvent(Object.assign(new Event("message"), {
          data: JSON.stringify({ version: 10, id: request.id,
            type: request.type === "hello" ? "ready" : "share-updated",
            ...(request.shareId ? { shareId: request.shareId } : {}) }),
        })));
      }
    }
    vi.stubGlobal("WebSocket", Socket);
    vi.stubGlobal("fetch", vi.fn(async () => new Response(JSON.stringify({
      protocol: 10, service: "piik-client", port: 39721, instanceToken: token,
      nativeMedia: { video: true, processAudio: false, systemAudio: true, hardwareH264: true, softwareVP8: true },
    }), { status: 200 })));
    const debug = await import("../src/client/lib/debug");
    debug.installBrowserDebug();
    const { NativeClient } = await import("../src/client/native/client");
    const { DEFAULT_QUALITY_SETTINGS } = await import("../src/shared/protocol");
    const client = await NativeClient.connect();
    expect(client).not.toBeNull();
    try { await client!.updateShare("share_123456", DEFAULT_QUALITY_SETTINGS); }
    finally { client!.close(); }
    const history = page.__PIIK_DEBUG__!.events().filter((event) => event.details.type === "update-share");
    expect(history.map((event) => event.event)).toEqual(["request", "response"]);
    expect(history[1]!.details.requestId).toBe(history[0]!.details.requestId);
    expect(history[1]!.details.durationMs).toBeGreaterThanOrEqual(0);
    expect(history[0]!.details.requested).toMatchObject({ profile: DEFAULT_QUALITY_SETTINGS });
    expect(await debug.exportBrowserDebug()).not.toContain(token);
  });

  it("reports an observed App mismatch without exposing its capability token", async () => {
    const page = browser();
    const token = "x".repeat(43);
    vi.stubGlobal("fetch", vi.fn(async () => new Response(JSON.stringify({
      protocol: 8, service: "piik-client", port: 39721, instanceToken: token,
    }))));
    const debug = await import("../src/client/lib/debug");
    debug.installBrowserDebug();
    const { NativeClient } = await import("../src/client/native/client");
    await expect(NativeClient.connect()).rejects.toMatchObject({ name: "NativeCompatibilityError" });
    expect(page.__PIIK_DEBUG__!.events()).toContainEqual(expect.objectContaining({
      scope: "native", event: "incompatible", details: { actualProtocol: 8, expectedProtocol: 10 },
    }));
    expect(await debug.exportBrowserDebug()).not.toContain(token);
  });
});
