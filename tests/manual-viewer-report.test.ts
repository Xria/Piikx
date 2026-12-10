import { gunzipSync } from "node:zlib";
import { act, createElement } from "react";
import { createRoot } from "react-dom/client";
import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ViewerReportButton, ViewerReportResults } from "../src/client/components/living/ViewerReportControl";
import { SignalingClient } from "../src/client/lib/signaling";
import { useHostViewerReports, type HostViewerReportsControl } from "../src/client/lib/use-host-viewer-reports";
import { setCopy } from "../src/client/ui/copy";
import { DEFAULT_ROUTE_POLICY, type ClientMessage, type ServerMessage } from "../src/shared/protocol";
import wireSamples from "./fixtures/wire-samples.json";

const interval = 300_000;
const roomId = "9527";
const roundId = "viewer_report_round_01";
const savedAt = "2026-01-01T19:04:05.678Z";
const filename = "viewer-20260102T030405.678901234+0800-r9527-12.json.gz";
let cleanup: (() => void | Promise<void>) | undefined;

afterEach(async () => {
  try {
    await cleanup?.();
  } finally {
    cleanup = undefined;
    vi.useRealTimers();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  }
});

function stubWindow(url = "https://share.test/") {
  const window = Object.assign(new EventTarget(), {
    location: new URL(url), setTimeout, clearTimeout, setInterval, clearInterval,
    HTMLIFrameElement: class {},
  });
  vi.stubGlobal("window", window);
  return window;
}

type Report = {
  events: { sequence: number; scope: string; event: string }[];
  history: { lastSequence: number | null };
};

type Post = {
  token: string | null;
  signal: AbortSignal;
  report: () => Promise<Report>;
  reply: (status: number) => void;
};

async function startUploads() {
  vi.useFakeTimers();
  stubWindow("https://share.test/?debug=1");
  vi.stubGlobal("document", { visibilityState: "visible" });
  // Debug opt-in is evaluated when the module loads.
  vi.resetModules();
  const debug = await import("../src/client/lib/debug");
  const { startViewerDebugUploads } = await import("../src/client/lib/debug-report-upload");
  const uninstall = debug.installBrowserDebug();
  const diagnostics = window.__PIIK_DEBUG__!;
  const record = (event: string) => {
    debug.debugEvent("test", event);
    return diagnostics.events().at(-1)!.sequence;
  };
  const initialSequence = record("baseline");
  const collect = vi.spyOn(debug, "collectBrowserDebug");
  const began = Date.now();
  const requestTicket = vi.fn(() => true);
  const sendFailure = vi.fn();
  const uploads = startViewerDebugUploads(requestTicket, initialSequence, sendFailure)!;
  cleanup = () => { uploads.dispose(); uninstall?.(); };

  const posts: Post[] = [];
  const waiters = new Map<number, (post: Post) => void>();
  let concurrent = 0;
  let maxConcurrent = 0;
  vi.stubGlobal("fetch", vi.fn((_url: string, init: RequestInit) => {
    const signal = init.signal!;
    const body = init.body as Blob;
    let abort: () => void;
    return new Promise<Response>((resolve, reject) => {
      maxConcurrent = Math.max(maxConcurrent, ++concurrent);
      abort = () => reject(signal.reason);
      signal.addEventListener("abort", abort, { once: true });
      const post: Post = {
        token: new Headers(init.headers).get("Authorization"), signal,
        report: async () => JSON.parse(gunzipSync(new Uint8Array(await body.arrayBuffer())).toString("utf8")),
        reply: status => resolve(new Response(null, { status })),
      };
      const index = posts.push(post) - 1;
      waiters.get(index)?.(post);
      waiters.delete(index);
    }).finally(() => {
      concurrent--;
      signal.removeEventListener("abort", abort);
    });
  }));

  function post(index: number): Promise<Post> {
    return posts[index] ? Promise.resolve(posts[index]!) : new Promise(resolve => waiters.set(index, resolve));
  }

  return { uploads, initialSequence, collect, record, diagnostics, requestTicket, sendFailure, post, posts,
    at: (elapsed: number) => vi.advanceTimersByTime(began + elapsed - Date.now()),
    maxConcurrent: () => maxConcurrent };
}

async function sequences(post: Post) {
  return (await post.report()).events.map(event => event.sequence);
}

describe("manual viewer debug uploads", () => {
  it("keeps the automatic ticket at 5:00 and only uploads events after the manual acknowledgement", async () => {
    const h = await startUploads();
    const first = h.record("before-manual");
    h.at(120_000);
    const manual = h.uploads.uploadManual(roundId, "manual");
    const manualPost = await h.post(0);
    expect(await sequences(manualPost)).toEqual([first]);
    manualPost.reply(204);
    await manual;
    const subsequent = h.record("after-manual");

    h.at(interval - 1);
    expect(h.requestTicket).not.toHaveBeenCalled();
    h.at(interval);
    expect(h.requestTicket).toHaveBeenCalledTimes(1);
    const auto = h.uploads.upload("auto");
    const autoPost = await h.post(1);
    expect(await sequences(autoPost)).toEqual([subsequent - 1, subsequent]); // Includes the upload's saved event.
    autoPost.reply(204);
    await auto;
  });

  it("uploads empty gzip reports and keeps the cursor across empty collections and a debug clear", async () => {
    const h = await startUploads();
    const initial = h.uploads.uploadManual(roundId, "empty-at-baseline");
    const initialPost = await h.post(0);
    expect(await initialPost.report()).toMatchObject({ events: [], history: { lastSequence: null } });
    initialPost.reply(204);
    await initial;

    const last = h.record("before-auto");
    h.at(interval);
    const auto = h.uploads.upload("auto");
    const autoPost = await h.post(1);
    expect(await autoPost.report()).toMatchObject({ history: { lastSequence: last } });
    expect(h.collect).toHaveBeenLastCalledWith(h.initialSequence);
    autoPost.reply(204);
    await auto;

    const manual = h.uploads.uploadManual(roundId, "after-auto");
    const manualPost = await h.post(2);
    expect((await manualPost.report()).events).toEqual([
      expect.objectContaining({ sequence: last + 1, scope: "debug-upload", event: "saved" }),
    ]);
    manualPost.reply(204);
    await manual;

    h.diagnostics.clear();
    const cleared = h.uploads.uploadManual(roundId, "empty-after-clear");
    const clearedPost = await h.post(3);
    const report = await clearedPost.report();
    expect(Array.isArray(report.events)).toBe(true);
    expect(report.events).toEqual([]);
    clearedPost.reply(204);
    await cleared;
    const next = h.uploads.uploadManual(roundId, "after-empty");
    const nextPost = await h.post(4);
    expect(h.collect).toHaveBeenLastCalledWith(last + 1);
    nextPost.reply(204);
    await next;
  });

  it.each([204, 503])("serializes a queued manual upload after an automatic HTTP %i", async status => {
    const h = await startUploads();
    const first = h.record("before-auto");
    h.at(interval);
    const auto = h.uploads.upload("auto");
    const autoPost = await h.post(0);
    expect(await sequences(autoPost)).toEqual([first]);
    const subsequent = h.record("while-auto-in-flight");
    const manual = h.uploads.uploadManual(roundId, "queued");
    expect(h.posts).toHaveLength(1);
    autoPost.reply(status);
    await auto;

    const manualPost = await h.post(1);
    expect(manualPost.token).toBe("Bearer queued");
    expect(await sequences(manualPost)).toEqual(status === 204
      ? [subsequent, subsequent + 1]
      : [first, subsequent, subsequent + 1]);
    expect(h.maxConcurrent()).toBe(1);
    manualPost.reply(204);
    await manual;
    expect(h.sendFailure).not.toHaveBeenCalled();
  });

  it("ignores a pre-requested ticket and skips a tick during manual uploads without shifting the interval", async () => {
    const h = await startUploads();
    h.at(interval);
    expect(h.requestTicket).toHaveBeenCalledTimes(1);
    const first = h.uploads.uploadManual(roundId, "manual-first");
    const firstPost = await h.post(0);
    await h.uploads.upload("stale-auto");
    firstPost.reply(204);
    await first;

    h.at(2 * interval - 1);
    const second = h.uploads.uploadManual(roundId, "manual-second");
    const secondPost = await h.post(1);
    h.at(2 * interval);
    expect(h.requestTicket).toHaveBeenCalledTimes(1);
    secondPost.reply(204);
    await second;
    expect(h.posts.map(post => post.token)).toEqual(["Bearer manual-first", "Bearer manual-second"]);
    expect(h.maxConcurrent()).toBe(1);

    h.at(3 * interval - 1);
    expect(h.requestTicket).toHaveBeenCalledTimes(1);
    h.at(3 * interval);
    expect(h.requestTicket).toHaveBeenCalledTimes(2);
  });

  it.each(["upload-failed", "timeout"] as const)("reports %s and retains unacknowledged events", async reason => {
    const h = await startUploads();
    const first = h.record("unacknowledged");
    const manual = h.uploads.uploadManual(roundId, "manual");
    const manualPost = await h.post(0);
    if (reason === "timeout") {
      h.at(29_999);
      expect(manualPost.signal.aborted).toBe(false);
      expect(h.sendFailure).not.toHaveBeenCalled();
      h.at(30_000);
      expect(manualPost.signal.aborted).toBe(true);
    } else {
      manualPost.reply(503);
    }
    await manual;
    expect(h.sendFailure.mock.calls).toEqual([[roundId, reason]]);

    const retry = h.uploads.uploadManual("viewer_report_round_02", "retry");
    const retryPost = await h.post(1);
    expect(await sequences(retryPost)).toEqual([first, first + 1]);
    expect(h.collect).toHaveBeenLastCalledWith(h.initialSequence);
    retryPost.reply(204);
    await retry;
  });

  it("aborts an automatic upload and resolves its queued manual request on cancellation", async () => {
    const h = await startUploads();
    h.record("before-auto");
    h.at(interval);
    const auto = h.uploads.upload("auto");
    const autoPost = await h.post(0);
    const manual = h.uploads.uploadManual(roundId, "queued");
    h.uploads.cancel();
    await Promise.all([auto, manual]);
    expect(autoPost.signal.aborted).toBe(true);
    expect(h.posts).toHaveLength(1);
    expect(h.sendFailure).not.toHaveBeenCalled();
  });
});

class ViewerSocket extends EventTarget {
  static readonly OPEN = 1;
  static readonly CLOSING = 2;
  readyState = ViewerSocket.OPEN;
  sent: ClientMessage[] = [];

  send(raw: string) { this.sent.push(JSON.parse(raw)); }
  close() { this.readyState = ViewerSocket.CLOSING; }
  open() { this.dispatchEvent(new Event("open")); }
  receive(data: string) { this.dispatchEvent(new MessageEvent("message", { data })); }
  disconnect() {
    this.close();
    this.dispatchEvent(Object.assign(new Event("close"), { code: 1006 }));
  }
}

function startSignaling(role: "host" | "viewer" = "viewer") {
  vi.useFakeTimers();
  stubWindow();
  const sockets: ViewerSocket[] = [];
  vi.stubGlobal("WebSocket", class extends ViewerSocket {
    constructor() { super(); sockets.push(this); }
  });
  const signal = new SignalingClient(role === "host"
    ? { role, roomId, clientId: "host_client_12345678", token: "a".repeat(64), routePolicy: DEFAULT_ROUTE_POLICY }
    : { role, roomId, clientId: "viewer_client_12345678" }, {
    onMessage: vi.fn(), onStatus: vi.fn(), onAccessRequired: vi.fn(), onTerminated: vi.fn(),
  });
  cleanup = () => signal.stop();
  signal.start();
  const socket = sockets[0]!;
  socket.open();
  const authenticated = wireSamples.serverMessages.find(sample => sample.name === `authenticated-${role}-minimal`)!.json;
  return { signal, sockets, socket, authenticated };
}

describe("viewer report signaling", () => {
  it.each(["ready", "debug-disabled", "unsupported"] as const)("subscribes as %s after each authentication", status => {
    const { signal, sockets, socket, authenticated } = startSignaling();
    const subscription = { type: "subscribe-viewer-report", status };
    signal.enableViewerReport(status);
    expect(socket.sent.map(message => message.type)).toEqual(["authenticate"]);
    socket.receive(authenticated);
    expect(socket.sent.slice(1)).toEqual([subscription]);

    socket.disconnect();
    vi.advanceTimersByTime(800);
    expect(sockets).toHaveLength(2);
    const next = sockets[1]!;
    next.open();
    expect(next.sent.map(message => message.type)).toEqual(["authenticate"]);
    next.receive(authenticated);
    expect(next.sent.slice(1)).toEqual([subscription]);
  });

  it("sends the exact Host request and Viewer failure messages once authenticated", () => {
    const host = startSignaling("host");
    try {
      expect(host.signal.requestViewerReports(roundId)).toBe(false);
      expect(host.socket.sent.map(message => message.type)).toEqual(["authenticate"]);
      host.socket.receive(host.authenticated);
      expect(host.signal.requestViewerReports(roundId)).toBe(true);
      expect(host.socket.sent.slice(1)).toEqual([{ type: "request-viewer-reports", requestId: roundId }]);
    } finally {
      host.signal.stop();
    }

    const viewer = startSignaling();
    viewer.signal.sendViewerReportFailed(roundId, "upload-failed");
    expect(viewer.socket.sent.map(message => message.type)).toEqual(["authenticate"]);
    viewer.socket.receive(viewer.authenticated);
    viewer.signal.sendViewerReportFailed(roundId, "upload-failed");
    viewer.signal.sendViewerReportFailed(roundId, "timeout");
    expect(viewer.socket.sent.slice(1)).toEqual([
      { type: "viewer-report-failed", requestId: roundId, reason: "upload-failed" },
      { type: "viewer-report-failed", requestId: roundId, reason: "timeout" },
    ]);
  });
});

type Started = Extract<ServerMessage, { type: "viewer-report-started" }>;
type Target = Started["targets"][number];

function target(name: string, status: Target["status"] = "waiting"): Target {
  return { peerId: `viewer_${name}`, displayName: name, status };
}

async function mountHost() {
  vi.useFakeTimers();
  const win = stubWindow();
  const page = Object.assign(new EventTarget(), { nodeType: 9, defaultView: win, documentElement: { lang: "en" } });
  Object.assign(win, { document: page });
  const container = Object.assign(new EventTarget(), {
    nodeType: 1, tagName: "DIV", namespaceURI: "http://www.w3.org/1999/xhtml", ownerDocument: page,
  });
  vi.stubGlobal("document", page);
  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  const root = createRoot(container as unknown as HTMLElement);
  const requestReports = vi.fn((_requestId: string) => true);
  let host: ReturnType<typeof useHostViewerReports>;
  function Probe() {
    host = useHostViewerReports(true, true, requestReports);
    return null;
  }
  cleanup = async () => { await act(() => root.unmount()); };
  await act(() => root.render(createElement(Probe)));

  const send = async (message: Parameters<ReturnType<typeof useHostViewerReports>["handleMessage"]>[0]) => {
    await act(() => host.handleMessage(message));
  };
  return {
    control: () => host.control!, send,
    async request() {
      const callCount = requestReports.mock.calls.length;
      await act(() => host.control!.onCollect());
      expect(requestReports).toHaveBeenCalledTimes(callCount + 1);
      return requestReports.mock.calls.at(-1)![0];
    },
    started: (requestId: string, targets: Target[]) => send({ type: "viewer-report-started", requestId, targets }),
    saved: (requestId: string, { peerId, displayName }: Target) =>
      send({ type: "viewer-report-saved", requestId, peerId, displayName, filename, savedAt }),
    async advance(ms: number) { await act(() => { vi.advanceTimersByTime(ms); }); },
    async disconnect() { await act(() => host.handleDisconnected()); },
    async reset() { await act(() => host.reset()); },
  };
}

const statuses = ["waiting", "saved", "debug-disabled", "unsupported", "failed", "disconnected", "timeout"] as const;

describe("host manual viewer reports", () => {
  it("tracks all seven viewer statuses and times out the remaining viewer at 35 seconds", async () => {
    const host = await mountHost();
    const [waiting, saved, disabled, unsupported, failed, disconnected, timeout] = [
      target("waiting"), target("saved"), target("debug-disabled", "debug-disabled"),
      target("unsupported", "unsupported"), target("failed"), target("disconnected"), target("timeout"),
    ] as const;
    const requestId = await host.request();
    await host.started(requestId, [waiting, saved, disabled, unsupported, failed, disconnected, timeout]);
    await host.saved(requestId, saved);
    for (const [{ peerId, displayName }, reason] of [
      [failed, "upload-failed"], [disconnected, "disconnected"], [timeout, "timeout"],
    ] as const) {
      await host.send({ type: "viewer-report-failed", requestId, peerId, displayName, reason });
    }
    expect(host.control().entries.map(entry => entry.status)).toEqual(statuses);
    expect(host.control().entries[1]).toMatchObject({ status: "saved", filename, savedAt });
    await host.advance(34_999);
    expect(host.control().entries[0]?.status).toBe("waiting");
    await host.advance(1);
    expect(host.control().entries.map(entry => entry.status)).toEqual(["timeout", ...statuses.slice(1)]);
  });

  it("starts the 30-second cooldown only when the server starts an empty round", async () => {
    const host = await mountHost();
    const requestId = await host.request();
    await host.advance(5_000);
    expect(host.control()).toMatchObject({ requesting: true, cooldownSeconds: 0, hasRound: false });
    await host.started(requestId, []);
    expect(host.control()).toMatchObject({ requesting: false, cooldownSeconds: 30, hasRound: true, entries: [] });
    await host.advance(29_999);
    expect(host.control().cooldownSeconds).toBe(1);
    await host.advance(1);
    expect(host.control().cooldownSeconds).toBe(0);
  });

  it("keeps previous results on rejection and uses the server's cooldown deadline", async () => {
    const host = await mountHost();
    const prior = await host.request();
    const viewer = target("saved");
    await host.started(prior, [viewer]);
    await host.saved(prior, viewer);
    const entries = host.control().entries;
    await host.advance(30_000);

    const rejected = await host.request();
    await host.send({ type: "viewer-report-rejected", requestId: rejected, reason: "cooldown", retryAfterMs: 2_501 });
    expect(host.control()).toMatchObject({ requesting: false, cooldownSeconds: 3, rejection: null, entries });
    await host.advance(501);
    expect(host.control().cooldownSeconds).toBe(2);
    await host.advance(2_000);

    const unavailable = await host.request();
    await host.send({ type: "viewer-report-rejected", requestId: unavailable, reason: "unavailable" });
    expect(host.control()).toMatchObject({ requesting: false, cooldownSeconds: 0, rejection: "unavailable", entries });
  });

  it("clears requesting when the server takes 10 seconds to start a round", async () => {
    const host = await mountHost();
    await host.request();
    await host.advance(9_999);
    expect(host.control()).toMatchObject({ requesting: true, rejection: null });
    await host.advance(1);
    expect(host.control()).toMatchObject({ requesting: false, rejection: "timeout", cooldownSeconds: 0 });
  });

  it("disconnects waiting viewers and pending starts while retaining saved results and cooldown", async () => {
    const host = await mountHost();
    await host.disconnect();
    expect(host.control()).toMatchObject({ requesting: false, rejection: null, hasRound: false, entries: [] });

    const viewer = target("saved");
    const requestId = await host.request();
    await host.started(requestId, [viewer, target("waiting")]);
    await host.saved(requestId, viewer);
    await host.advance(1_000);
    await host.disconnect();
    const entries = host.control().entries;
    expect(entries).toMatchObject([{ status: "saved", filename, savedAt }, { status: "disconnected" }]);
    expect(host.control()).toMatchObject({ cooldownSeconds: 29, rejection: null });
    await host.disconnect();
    expect(host.control().entries).toBe(entries);

    await host.advance(29_000);
    await host.request();
    await host.disconnect();
    await host.advance(10_000);
    expect(host.control()).toMatchObject({ requesting: false, rejection: "disconnected", entries });
  });

  it("resets the active round and removes both round and pending-start timers", async () => {
    const host = await mountHost();
    await host.started(await host.request(), [target("waiting")]);
    expect(vi.getTimerCount()).toBe(2);
    await host.reset();
    expect(vi.getTimerCount()).toBe(0);
    const cleared = { hasRound: false, entries: [], requesting: false, cooldownSeconds: 0, rejection: null };
    expect(host.control()).toMatchObject(cleared);
    await host.request();
    expect(vi.getTimerCount()).toBe(1);
    await host.reset();
    expect(vi.getTimerCount()).toBe(0);
    await host.advance(35_000);
    expect(host.control()).toMatchObject(cleared);
  });

  it.each([
    { lang: "zh", vis: false, action: "收集观看端报告", cooldown: "12 秒后可再次收集",
      collecting: "正在收集报告，已保存 1 份，共 7 位观众。", complete: "收集结束，已保存 1 份，共 7 位观众。",
      empty: "当前没有在线观众。", saved: "已保存" },
    { lang: "en", vis: false, action: "Collect Viewer reports", cooldown: "Collect reports again in 12s",
      collecting: "Collecting reports. Saved 1 of 7.", complete: "Collection finished. Saved 1 of 7.",
      empty: "No Viewers are online.", saved: "Saved" },
    { lang: "en", vis: true, action: "Collect Viewer reports", cooldown: "Collect reports again in 12s",
      collecting: "Collecting reports. Saved 1 of 7.", complete: "Collection finished. Saved 1 of 7.",
      empty: "No Viewers are online.", saved: "Saved" },
  ] as const)("renders accessible $lang controls and results with vis=$vis", copy => {
    setCopy({ lang: copy.lang, vis: copy.vis });
    const control: HostViewerReportsControl = {
      connected: true, requesting: false, cooldownSeconds: 0, hasRound: true, rejection: null, onCollect: vi.fn(),
      entries: statuses.map(status => ({ id: status, peerId: status, viewerName: `Viewer ${status}`, status,
        ...(status === "saved" ? { filename, savedAt } : {}) })),
    };
    const button = renderToStaticMarkup(createElement(ViewerReportButton, { control }));
    expect(button).toContain(`aria-label="${copy.action}"`);
    const cooling = renderToStaticMarkup(createElement(ViewerReportButton, { control: { ...control, cooldownSeconds: 12 } }));
    expect(cooling).toContain(`aria-label="${copy.cooldown}"`);
    expect(cooling).toMatch(/<button[^>]* disabled=""/);
    expect(cooling).toContain(copy.vis ? 'aria-hidden="true">12″</span>' : `>${copy.cooldown}</span>`);

    const renderResults = (entries: HostViewerReportsControl["entries"]) =>
      renderToStaticMarkup(createElement(ViewerReportResults, { control: { ...control, entries } }));
    const results = renderResults(control.entries);
    expect(results).toContain('aria-live="polite"');
    for (const status of statuses) expect(results).toContain(`data-status="${status}"`);
    expect(results).toContain(copy.collecting);
    expect(results).toContain(`>${copy.saved}</span>`);
    expect(results).toContain(`dateTime="${savedAt}">03:04:05 +08:00</time>`);
    expect(filename).toMatch(/^viewer-\d{8}T\d{6}\.\d{9}(?:Z|\+0800)-r[1-9]\d{3}-\d+\.json\.gz$/);
    expect(results).toContain(`<span class="lr-viewer-report-filename" title="${filename}">${filename}</span>`);

    const complete = renderResults(control.entries.map(entry => entry.status === "waiting" ? { ...entry, status: "timeout" } : entry));
    const empty = renderResults([]);
    expect(complete).toContain(copy.complete);
    expect(empty).toContain(copy.empty);
    if (copy.vis) {
      expect(results).toContain('<span aria-hidden="true">⏳ 1/7</span>');
      expect(results).toContain('<span aria-hidden="true">✓</span>');
      expect(results).toContain(`<span class="visually-hidden">${copy.saved}</span>`);
      expect(complete).toContain('<span aria-hidden="true">💾 1/7</span>');
      expect(empty).toContain('<span aria-hidden="true">👥 0</span>');
    }
  });
});
