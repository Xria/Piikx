import { Buffer } from "node:buffer";
import { act, createElement } from "react";
import { createRoot } from "react-dom/client";
import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { PlaybackControls } from "../src/client/components/living/PlaybackControls";
import type { DebugScreenshotControl } from "../src/client/components/living/DebugScreenshotPopover";
import * as controls from "../src/client/components/living/primitives";
import * as debug from "../src/client/lib/debug";
import { downloadBlob } from "../src/client/lib/download";
import { readRoomPreferences } from "../src/client/lib/room-preferences";
import { SignalingClient } from "../src/client/lib/signaling";
import { useHostDebugScreenshot } from "../src/client/media/use-host-debug-screenshot";
import { createViewerDebugScreenshotUpload } from "../src/client/media/viewer-debug-screenshot";
import { createViewerDebugClip } from "../src/client/media/viewer-debug-clip";
import {
  DEBUG_CLIP_CHANNEL,
  buildClipFilename,
  clipBitsPerSecond,
  pickClipEncoderConfig,
  receiveClip,
  sendClip,
} from "../src/client/media/video-clip";
import {
  buildScreenshotFilename,
  captureVideoFramePng,
  fetchDebugScreenshotPng,
  isPngBlob,
  sanitizeScreenshotFilenamePart,
} from "../src/client/media/video-screenshot";
import type { NativeClient } from "../src/client/native/client";
import { say } from "../src/client/ui/copy";
import type { ClientMessage, ServerMessage } from "../src/shared/protocol";
import wireSamples from "./fixtures/wire-samples.json";

vi.mock("../src/client/lib/download", () => ({ downloadBlob: vi.fn() }));

const pngBytes = Uint8Array.from(Buffer.from(
  "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC", "base64",
));
const png = new Blob([pngBytes], { type: "image/png" });
const fakePng = new Blob(["fake PNG"], { type: "image/png" });
const colorSpace = { primaries: "smpte170m", transfer: "bt709", matrix: "bt709", fullRange: false } as const;
const roomId = "9527";
const batchTime = new Date("2026-01-01T19:04:05.678Z");
const batchStamp = "2026-01-02T03-04-05-678+08-00";
const batchPrefix = `piik-${batchStamp}-r9527-`;

let unmountHost: (() => Promise<void>) | undefined;
const roomPreferencesKey = "piik:room-preferences:v1";
const storedPreferences = new Map<string, string>();

afterEach(async () => {
  await unmountHost?.();
  unmountHost = undefined;
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.clearAllMocks();
  vi.restoreAllMocks();
  storedPreferences.clear();
});

function video(readyState = 2, videoWidth = 1920, videoHeight = 1080): HTMLVideoElement {
  return { readyState, videoWidth, videoHeight, paused: true } as HTMLVideoElement;
}

function stubCanvas() {
  const drawImage = vi.fn();
  const canvas = {
    width: 0,
    height: 0,
    getContext: vi.fn(() => ({ drawImage })),
    toBlob: vi.fn((callback: BlobCallback, _type: string) => callback(png)),
  };
  const createElement = vi.fn(() => canvas);
  vi.stubGlobal("document", { createElement });
  vi.stubGlobal("HTMLMediaElement", { HAVE_CURRENT_DATA: 2 });
  vi.stubGlobal("VideoFrame", undefined);
  return { canvas, createElement, drawImage };
}

function screenshotRequests(fetch: ReturnType<typeof vi.fn<typeof globalThis.fetch>>) {
  return fetch.mock.calls.map(([url, init]) => ({
    url, method: init?.method, authorization: new Headers(init?.headers).get("Authorization"),
  }));
}

describe("video screenshot utilities", () => {
  it("draws the current video frame at its original dimensions and exports a PNG", async () => {
    const { canvas, createElement, drawImage } = stubCanvas();
    const source = video();

    const frame = await captureVideoFramePng(source);

    expect(frame).toEqual({ blob: png, width: 1920, height: 1080 });
    expect(frame?.blob.type).toBe("image/png");
    expect(createElement).toHaveBeenCalledWith("canvas");
    expect(canvas).toMatchObject({ width: 1920, height: 1080 });
    expect(canvas.getContext).toHaveBeenCalledWith("2d", { colorSpace: "srgb" });
    expect(drawImage).toHaveBeenCalledWith(source, 0, 0, 1920, 1080);
    expect(canvas.toBlob).toHaveBeenCalledWith(expect.any(Function), "image/png");
  });

  it.each([
    ["hasn't decoded a frame", 1, 1920, 1080],
    ["has zero width", 2, 0, 1080],
    ["has zero height", 2, 1920, 0],
  ] as const)("skips a video that %s", async (_reason, readyState, width, height) => {
    const { createElement } = stubCanvas();

    await expect(captureVideoFramePng(video(readyState, width, height))).resolves.toBeNull();
    expect(createElement).not.toHaveBeenCalled();
  });

  it("checks PNG bytes even when the Blob claims to be a PNG", async () => {
    await expect(isPngBlob(png)).resolves.toBe(true);
    await expect(isPngBlob(fakePng)).resolves.toBe(false);
    await expect(isPngBlob(png.slice(0, 7, "image/png"))).resolves.toBe(false);
  });

  it("uses a common batch timestamp and cleans filename parts for each capture path", () => {
    const batch = { timestamp: batchStamp, roomId, width: 1920, height: 1080 };
    const displayName = '  观众/<A>:\\B*? "C"\t\n-D_2  ';
    const viewer = {
      ...batch, kind: "viewer", displayName, peerId: "1234/56789", codec: "VIDEO/H264", route: "p2p",
    } as const;

    expect(sanitizeScreenshotFilenamePart(displayName)).toBe("观众AB C -D_2");
    expect(sanitizeScreenshotFilenamePart("/:*?")).toBe("viewer");
    expect(buildScreenshotFilename({ ...batch, kind: "host-source", source: "hdr" }))
      .toBe(batchPrefix + "1-host-source-1920x1080-hdr.png");
    expect(buildScreenshotFilename({ ...batch, kind: "host-preview" }))
      .toBe(batchPrefix + "2-host-preview-1920x1080.png");
    expect(buildScreenshotFilename({ ...viewer, nativeCapture: true }))
      .toBe(batchPrefix + "3-viewer-观众AB C -D_2-12345678-1920x1080-h264-p2p.png");
    expect(buildScreenshotFilename({ ...viewer, nativeCapture: false, displayName: "/:*?", peerId: undefined }))
      .toBe(batchPrefix + "2-viewer-viewer-1920x1080-h264-p2p.png");
  });

  it.each(["read", "throw"] as const)("closes the VideoFrame when colorSpace getters %s", async behavior => {
    stubCanvas();
    const source = video();
    const close = vi.fn();
    const construct = vi.fn();
    vi.stubGlobal("VideoFrame", class {
      constructor(input: HTMLVideoElement) { construct(input); }
      close = close;
      get colorSpace() {
        return {
          ...colorSpace,
          get fullRange() {
            if (behavior === "throw") throw new Error("Color space unavailable");
            return colorSpace.fullRange;
          },
        };
      }
    });

    const frame = await captureVideoFramePng(source);

    expect(frame?.blob).toBe(png);
    expect(frame?.colorSpace).toEqual(behavior === "read" ? colorSpace : undefined);
    expect(construct).toHaveBeenCalledExactlyOnceWith(source);
    expect(close).toHaveBeenCalledTimes(1);
  });

  it("retries the first GET failure and acknowledges a validated PNG with DELETE", async () => {
    const url = "/api/debug-screenshot";
    const fetch = vi.fn<typeof globalThis.fetch>()
      .mockRejectedValueOnce(new TypeError("Connection interrupted"))
      .mockResolvedValueOnce(new Response(png))
      .mockResolvedValueOnce(new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetch);

    const result = await fetchDebugScreenshotPng(url, "download-token");

    expect(await result.arrayBuffer()).toEqual(await png.arrayBuffer());
    expect(screenshotRequests(fetch)).toEqual(["GET", "GET", "DELETE"].map(method => ({
      url, method, authorization: "Bearer download-token",
    })));
  });

  it("rejects invalid PNG downloads after the retry without sending DELETE", async () => {
    const fetch = vi.fn<typeof globalThis.fetch>().mockImplementation(async () => new Response(fakePng));
    vi.stubGlobal("fetch", fetch);

    await expect(fetchDebugScreenshotPng("/api/debug-screenshot", "download-token")).rejects.toThrow(/not a PNG/);
    expect(screenshotRequests(fetch).map(({ method }) => method)).toEqual(["GET", "GET"]);
  });
});

function renderControls(debugScreenshot?: DebugScreenshotControl) {
  return renderToStaticMarkup(createElement(PlaybackControls, {
    videoRef: { current: null },
    stream: null,
    canPlay: false,
    theaterMode: false,
    onPlay: () => {},
    onToggleTheater: () => {},
    ...(debugScreenshot ? { debugScreenshot } : {}),
  }));
}

function buttonsWithLabel(markup: string, label: string) {
  return (markup.match(/<button\b[^>]*>/g) ?? []).filter(button => button.includes(`aria-label="${label}"`));
}

type CaptureContext = NonNullable<ReturnType<Parameters<typeof useHostDebugScreenshot>[1]>>;
type CaptureSignal = NonNullable<CaptureContext["signal"]>;

async function mountHost(native: CaptureContext["native"] = null) {
  const request = vi.fn((_id: string, _clipSeconds?: number) => true);
  const clipSignal = vi.fn<CaptureSignal["sendDebugClipSignal"]>(() => true);
  const context: CaptureContext = {
    roomId, video: video(), signal: { requestDebugScreenshot: request, sendDebugClipSignal: clipSignal }, native,
    iceConfig: { iceServers: [{ urls: ["stun:stun.example.test:3478"] }] },
  };
  const readContext = vi.fn((current: CaptureContext) => current);
  const page = Object.assign(new EventTarget(), {
    nodeType: 9, defaultView: window, createElement: document.createElement,
  });
  const container = Object.assign(new EventTarget(), { nodeType: 1, tagName: "DIV", ownerDocument: page });
  const root = createRoot(container as unknown as HTMLElement);
  let state: ReturnType<typeof useHostDebugScreenshot> | undefined;

  function Harness({ enabled, current }: { enabled: boolean; current: CaptureContext }) {
    state = useHostDebugScreenshot(enabled, () => readContext(current));
    return null;
  }

  const render = (enabled = true, current = context) => act(() => root.render(createElement(Harness, { enabled, current })));

  unmountHost = async () => {
    await act(() => root.unmount());
    state = undefined;
    unmountHost = undefined;
  };
  await render();

  return {
    get current() { return state!; },
    get control() { return state!.control!; },
    request, clipSignal, readContext, render,
    async capture() {
      await act(async () => { state!.control!.onCapture(); });
      return request.mock.lastCall![0];
    },
  };
}

function nativeCapture(supported: boolean) {
  const captureDebugSnapshot = vi.fn<NativeClient["captureDebugSnapshot"]>().mockResolvedValue({
    blob: new Blob([png], { type: "image/png" }), width: 2560, height: 1440, hdr: true,
  });
  const client = { health: { nativeMedia: { debugSnapshot: supported } }, captureDebugSnapshot };
  return { native: { client: client as unknown as NativeClient, shareId: "active-share" }, captureDebugSnapshot };
}

function readyMessage(requestId: string, peerId: string): Extract<ServerMessage, { type: "debug-screenshot-ready" }> {
  return {
    type: "debug-screenshot-ready", requestId, peerId, displayName: "Alice", downloadToken: "viewer-download-token",
    bytes: png.size, width: 1280, height: 720, codec: "video/H264", route: "p2p", colorSpace,
  };
}

describe("host debug screenshots", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(batchTime);
    stubCanvas();
    vi.stubGlobal("window", {
      setTimeout, clearTimeout, HTMLIFrameElement: class {},
      localStorage: {
        getItem: (key: string) => storedPreferences.get(key) ?? null,
        setItem: (key: string, value: string) => storedPreferences.set(key, value),
      },
    });
    vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  });

  it("omits the screenshot button and results when the playback control prop is absent", () => {
    const markup = renderControls();

    expect(buttonsWithLabel(markup, say("debug.screenshot.action"))).toHaveLength(0);
    expect(markup).not.toContain("lr-debug-screenshot");
  });

  it("defaults to two seconds and preserves other preferences when the saved delay is invalid", () => {
    expect(readRoomPreferences().debugScreenshotDelaySeconds).toBe(2);
    for (const value of [1, 2, 3, 4, 5, 0, 6, 2.5, "3", null]) {
      storedPreferences.set(roomPreferencesKey, JSON.stringify({ pictureFit: "cover", debugScreenshotDelaySeconds: value }));
      const expected = typeof value === "number" && Number.isInteger(value) && value >= 1 && value <= 5 ? value : 2;
      expect(readRoomPreferences()).toMatchObject({ pictureFit: "cover", debugScreenshotDelaySeconds: expected });
    }
  });

  it("uses the latest capture context at the deadline and starts the five-second cooldown then", async () => {
    const { drawImage } = stubCanvas();
    const host = await mountHost();
    const { native, captureDebugSnapshot } = nativeCapture(true);
    const latestVideo = video(2, 1280, 720);
    const latestRequest = vi.fn((_id: string) => true);
    const latestContext = { roomId: "6204", video: latestVideo, signal: { requestDebugScreenshot: latestRequest, sendDebugClipSignal: vi.fn(() => true) }, native };

    await act(() => host.control.onDelayedCapture());
    expect(host.control).toMatchObject({ pendingDelaySeconds: 2, cooldownSeconds: 0, resultsOpen: false });
    await act(() => host.control.onCapture());
    await act(() => vi.advanceTimersByTime(1_000));
    expect(host.control.pendingDelaySeconds).toBe(1);
    await host.render(true, latestContext);
    await act(() => vi.advanceTimersByTime(999));
    expect(host.readContext).not.toHaveBeenCalled();

    await act(async () => { vi.advanceTimersByTime(1); });
    expect(host.readContext).toHaveBeenCalledExactlyOnceWith(latestContext);
    expect(host.request).not.toHaveBeenCalled();
    expect(latestRequest).toHaveBeenCalledExactlyOnceWith(expect.any(String));
    expect(drawImage).toHaveBeenCalledExactlyOnceWith(latestVideo, 0, 0, 1280, 720);
    expect(captureDebugSnapshot).toHaveBeenCalledExactlyOnceWith(native.shareId, expect.any(AbortSignal));
    expect(host.control).toMatchObject({ pendingDelaySeconds: 0, cooldownSeconds: 5, resultsOpen: true });
    await act(() => host.control.onDelayedCapture());
    expect(host.control.pendingDelaySeconds).toBe(0);
    await act(() => vi.advanceTimersByTime(5_000));
    expect(host.control.cooldownSeconds).toBe(0);
  });

  it("uses wall time when a background timer fires late", async () => {
    const host = await mountHost();
    await act(() => host.control.onChangeDelaySeconds(5));
    await act(() => host.control.onDelayedCapture());
    expect(host.control.pendingDelaySeconds).toBe(5);
    vi.setSystemTime(batchTime.getTime() + 5_000);
    await act(async () => { vi.advanceTimersByTime(1_000); });
    expect(host.request).toHaveBeenCalledTimes(1);
    expect(host.control).toMatchObject({ pendingDelaySeconds: 0, cooldownSeconds: 5 });
  });

  it("renders the delay setting and wires its choices and the cancelable playback action", async () => {
    const button = vi.spyOn(controls, "Btn");
    const choice = vi.spyOn(controls, "SegmentedChoice");
    const event = vi.spyOn(debug, "debugEvent");
    const host = await mountHost();
    const delayedLabel = (seconds: string) => say("debug.screenshot.delayedIn", { seconds });
    const options = [1, 2, 3, 4, 5].map(seconds => say("debug.screenshot.seconds", { seconds: String(seconds) }));
    let markup = renderControls(host.control);
    expect(markup).not.toContain("is-compact-only");
    expect(markup).toContain('role="radiogroup"');
    expect(markup).toContain(say("debug.screenshot.delayHint"));
    // The delay choices come first, followed by the 5 s / 15 s clip lengths.
    expect(markup.match(/type="radio"/g)).toHaveLength(options.length + 2);
    expect(markup).toContain(say("debug.screenshot.clipHint"));
    for (const option of options) expect(markup).toContain(`type="radio" aria-label="${option}"`);
    expect(markup.match(/<input type="radio"[^>]*checked=""[^>]*>/)?.[0]).toContain(`aria-label="${options[1]}"`);
    expect(buttonsWithLabel(markup, delayedLabel("2"))).toHaveLength(2);

    const choiceFor = (label: string) => choice.mock.calls.findLast(([props]) => props.label === label)![0];
    await act(() => choiceFor(say("debug.screenshot.delayed")).onChange("5"));
    expect(readRoomPreferences().debugScreenshotDelaySeconds).toBe(5);
    await act(() => choiceFor(say("debug.screenshot.clipSeconds")).onChange("15"));
    expect(readRoomPreferences()).toMatchObject({ debugScreenshotDelaySeconds: 5, debugClipSeconds: 15 });
    button.mockClear();
    markup = renderControls(host.control);
    expect(markup.match(/<input type="radio"[^>]*checked=""[^>]*>/)?.[0]).toContain(`aria-label="${options[4]}"`);
    expect(buttonsWithLabel(markup, delayedLabel("5"))).toHaveLength(2);
    await act(() => button.mock.calls.find(([props]) => props.title === "debug.screenshot.delayedIn")![0].onClick!());
    button.mockClear();
    markup = renderControls(host.control);
    const cancelLabel = say("debug.screenshot.cancelDelay", { seconds: "5" });
    const cancelButtons = buttonsWithLabel(markup, cancelLabel);
    expect(cancelButtons).toHaveLength(2);
    expect(cancelButtons.every(btn => btn.includes('aria-pressed="true"') && !btn.includes(' disabled=""'))).toBe(true);
    expect(buttonsWithLabel(markup, say("debug.screenshot.action")).every(btn => btn.includes(' disabled=""'))).toBe(true);
    expect(markup).toContain('class="lr-debug-screenshot-countdown" aria-hidden="true">5</span>');
    await act(() => button.mock.calls.find(([props]) => props.title === "debug.screenshot.cancelDelay")![0].onClick!());
    expect(event).toHaveBeenCalledWith("debug-screenshot", "delayed-canceled", { remainingSeconds: 5, kind: "frame" });
    await act(() => vi.advanceTimersByTime(5_000));
    expect(host.control).toMatchObject({ pendingDelaySeconds: 0, cooldownSeconds: 0, resultsOpen: false });
    expect(host.request).not.toHaveBeenCalled();
  });

  it.each(["reset", "disabled", "unmounted"] as const)("clears the delay timer when %s", async action => {
    const host = await mountHost();
    await act(() => host.control.onDelayedCapture());
    expect(vi.getTimerCount()).toBe(1);
    switch (action) {
      case "reset": await act(() => host.current.reset()); break;
      case "disabled":
        await host.render(false);
        expect(host.current.control).toBeUndefined();
        await host.render();
        break;
      case "unmounted": await unmountHost!(); break;
    }
    expect(vi.getTimerCount()).toBe(0);
    await act(() => vi.advanceTimersByTime(5_000));
    expect(host.request).not.toHaveBeenCalled();
    if (action !== "unmounted") expect(host.control.pendingDelaySeconds).toBe(0);
  });

  it("disables the playback button for five seconds and shows the remaining time", async () => {
    const host = await mountHost();
    const expectButton = (seconds: number) => {
      const markup = renderControls(host.control);
      const buttons = buttonsWithLabel(markup, say("debug.screenshot.action"));
      expect(buttons.length).toBeGreaterThan(0);
      for (const button of buttons) expect(button.includes(' disabled=""')).toBe(seconds > 0);
      const delayButtons = buttonsWithLabel(markup, say("debug.screenshot.delayedIn", { seconds: "2" }));
      expect(delayButtons).toHaveLength(2);
      for (const button of delayButtons) expect(button.includes(' disabled=""')).toBe(seconds > 0);
      const wrappers = [...markup.matchAll(/(<span class="lr-debug-screenshot-capture"[^>]*>)(<button[^>]*>)/g)];
      const cooldownLabel = say("debug.screenshot.cooldown", { seconds: String(seconds) });
      for (const action of [buttons, delayButtons]) {
        const actionWrappers = wrappers.filter(([, , button]) => action.includes(button));
        expect(actionWrappers).toHaveLength(2);
        for (const [, wrapper] of actionWrappers) {
          if (seconds > 0) {
            expect(wrapper).toContain(`data-cooldown="${cooldownLabel}"`);
            expect(wrapper).toContain(`aria-label="${cooldownLabel}"`);
          } else {
            expect(wrapper).not.toContain("data-cooldown");
          }
        }
      }
    };

    expectButton(0);
    await host.capture();
    expectButton(5);
    await act(() => vi.advanceTimersByTime(1_000));
    expectButton(4);
    await host.capture();
    expect(host.request).toHaveBeenCalledTimes(1);
    await act(() => vi.advanceTimersByTime(3_999));
    expectButton(1);
    await act(() => vi.advanceTimersByTime(1));
    expectButton(0);
    await host.capture();
    expect(host.request).toHaveBeenCalledTimes(2);
  });

  it("aligns local cooldown with the server retryAfterMs deadline", async () => {
    const host = await mountHost();
    const requestId = await host.capture();
    await act(() => vi.advanceTimersByTime(1_000));

    await act(() => host.current.handleMessage({
      type: "debug-screenshot-rejected", requestId, reason: "cooldown", retryAfterMs: 1_250,
    }));

    expect(host.control.cooldownSeconds).toBe(2);
    await act(() => vi.advanceTimersByTime(250));
    expect(host.control.cooldownSeconds).toBe(1);
    await act(() => vi.advanceTimersByTime(999));
    expect(host.control.cooldownSeconds).toBe(1);
    await act(() => vi.advanceTimersByTime(1));
    expect(host.control.cooldownSeconds).toBe(0);
    await host.capture();
    expect(host.request).toHaveBeenCalledTimes(2);
  });

  it("captures the native source and preview, then resolves each viewer independently", async () => {
    const { native, captureDebugSnapshot } = nativeCapture(true);
    const host = await mountHost(native);
    const requestId = await host.capture();
    const status = () => Object.fromEntries(host.control.entries.map(entry => [entry.id, entry.status]));
    const targets = [
      { peerId: "ready-peer", displayName: "Alice", supported: true },
      { peerId: "no-frame-peer", displayName: "Bob", supported: true },
      { peerId: "disconnected-peer", displayName: "Carol", supported: true },
      { peerId: "waiting-peer", displayName: "Dan", supported: true },
      { peerId: "legacy-peer", displayName: "Eve", supported: false },
    ];

    expect(host.control.resultsOpen).toBe(true);
    expect(captureDebugSnapshot).toHaveBeenCalledExactlyOnceWith(native.shareId, expect.any(AbortSignal));
    expect(downloadBlob).toHaveBeenCalledWith(expect.any(Blob), batchPrefix + "1-host-source-2560x1440-hdr.png");
    expect(downloadBlob).toHaveBeenCalledWith(png, batchPrefix + "2-host-preview-1920x1080.png");
    expect(status()).toEqual({ "host-source": "download-started", "host-preview": "download-started" });
    await act(() => host.current.handleMessage({ type: "debug-screenshot-started", requestId, targets }));
    expect(status()).toMatchObject({
      "viewer:ready-peer": "waiting", "viewer:no-frame-peer": "waiting", "viewer:disconnected-peer": "waiting",
      "viewer:waiting-peer": "waiting", "viewer:legacy-peer": "legacy-unsupported",
    });

    const fetch = vi.fn<typeof globalThis.fetch>()
      .mockResolvedValueOnce(new Response(png))
      .mockImplementationOnce(async () => {
        expect(downloadBlob).toHaveBeenCalledTimes(2);
        return new Response(null, { status: 204 });
      });
    vi.stubGlobal("fetch", fetch);
    await act(() => host.current.handleMessage(readyMessage(requestId, "ready-peer")));
    expect(screenshotRequests(fetch)).toEqual(["GET", "DELETE"].map(method => ({
      url: "/api/debug-screenshot", method, authorization: "Bearer viewer-download-token",
    })));
    const entry = host.control.entries.find(item => item.id === "viewer:ready-peer")!;
    const filename = batchPrefix + "3-viewer-Alice-ready-pe-1280x720-h264-p2p.png";
    expect(entry).toMatchObject({
      status: "download-started", width: 1280, height: 720, codec: "video/H264", route: "p2p",
      colorSpace, filename, blob: expect.any(Blob),
    });
    expect(await entry.blob!.arrayBuffer()).toEqual(await png.arrayBuffer());
    expect(vi.mocked(downloadBlob).mock.lastCall?.[0]).toBe(entry.blob);
    expect(downloadBlob).toHaveBeenLastCalledWith(entry.blob, filename);
    expect(buttonsWithLabel(renderControls(host.control), say("debug.screenshot.redownload"))).toHaveLength(3);

    await act(() => host.control.onRedownload(entry.id));
    expect(downloadBlob).toHaveBeenCalledTimes(4);
    expect(vi.mocked(downloadBlob).mock.lastCall?.[0]).toBe(entry.blob);
    expect(downloadBlob).toHaveBeenLastCalledWith(entry.blob, filename);
    expect(fetch).toHaveBeenCalledTimes(2);

    await act(() => {
      host.current.handleMessage({
        type: "debug-screenshot-failed", requestId, peerId: "no-frame-peer", displayName: "Bob", reason: "no-frame",
      });
      host.current.handleMessage({
        type: "debug-screenshot-failed", requestId, peerId: "disconnected-peer", displayName: "Carol", reason: "disconnected",
      });
    });
    await act(() => vi.advanceTimersByTime(9_999));
    expect(status()).toMatchObject({
      "viewer:no-frame-peer": "no-frame", "viewer:disconnected-peer": "disconnected", "viewer:waiting-peer": "waiting",
    });
    await act(() => vi.advanceTimersByTime(1));
    expect(status()).toEqual({
      "host-source": "download-started", "host-preview": "download-started", "viewer:ready-peer": "download-started",
      "viewer:no-frame-peer": "no-frame", "viewer:disconnected-peer": "disconnected",
      "viewer:waiting-peer": "timeout", "viewer:legacy-peer": "legacy-unsupported",
    });
  });

  it("keeps the local preview available when the App cannot capture the native source", async () => {
    const { native, captureDebugSnapshot } = nativeCapture(false);
    const host = await mountHost(native);
    const requestId = await host.capture();
    await act(() => host.current.handleMessage({ type: "debug-screenshot-started", requestId, targets: [] }));

    expect(captureDebugSnapshot).not.toHaveBeenCalled();
    expect(host.control.entries).toMatchObject([
      { id: "host-source", status: "app-unsupported" },
      { id: "host-preview", status: "download-started", blob: png },
    ]);
    expect(host.control.noViewers).toBe(true);
    expect(downloadBlob).toHaveBeenCalledExactlyOnceWith(png, batchPrefix + "2-host-preview-1920x1080.png");
  });

  it("records the native capture error alongside the batch request ID", async () => {
    const { native, captureDebugSnapshot } = nativeCapture(true);
    const error = new Error("Snapshot unavailable");
    captureDebugSnapshot.mockRejectedValueOnce(error);
    const report = vi.spyOn(debug, "debugError");
    const host = await mountHost(native);
    const requestId = await host.capture();

    expect(report).toHaveBeenCalledWith("debug-screenshot", "native-snapshot-failed", error, { requestId });
    expect(host.control.entries).toMatchObject([
      { id: "host-source", status: "source-unavailable" },
      { id: "host-preview", status: "download-started" },
    ]);
  });

  it.each(["stopping sharing", "unmounting"] as const)("clears results and cancels pending work when %s", async action => {
    const host = await mountHost();
    const requestId = await host.capture();
    const targets = ["ready-peer", "pending-peer", "waiting-peer"].map(peerId => ({
      peerId, displayName: "Alice", supported: true,
    }));
    await act(() => host.current.handleMessage({ type: "debug-screenshot-started", requestId, targets }));
    let finishGet!: (response: Response) => void;
    const pendingGet = new Promise<Response>(resolve => { finishGet = resolve; });
    const fetch = vi.fn<typeof globalThis.fetch>()
      .mockResolvedValueOnce(new Response(png))
      .mockResolvedValueOnce(new Response(null, { status: 204 }))
      .mockReturnValueOnce(pendingGet);
    vi.stubGlobal("fetch", fetch);
    await act(() => host.current.handleMessage(readyMessage(requestId, "ready-peer")));
    await act(() => host.current.handleMessage(readyMessage(requestId, "pending-peer")));
    const signal = fetch.mock.lastCall?.[1]?.signal;
    expect(signal?.aborted).toBe(false);
    expect(host.control.entries.filter(entry => entry.blob).map(entry => entry.id))
      .toEqual(["host-source", "viewer:ready-peer"]);
    expect(downloadBlob).toHaveBeenCalledWith(png, batchPrefix + "1-host-source-1920x1080-browser.png");

    if (action === "stopping sharing") await act(() => host.current.reset());
    else await unmountHost!();

    expect(signal?.aborted).toBe(true);
    expect(vi.getTimerCount()).toBe(0);
    await act(() => finishGet(new Response(png)));
    const current = action === "unmounting" ? await mountHost() : host;
    expect(current.control.entries).toEqual([]);
    expect(current.control.resultsOpen).toBe(false);
    expect(current.control.cooldownSeconds).toBe(0);
    await act(() => current.control.onRedownload("viewer:ready-peer"));
    expect(downloadBlob).toHaveBeenCalledTimes(2);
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
  receive(message: ServerMessage) {
    this.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(message) }));
  }
  disconnect() {
    this.close();
    this.dispatchEvent(Object.assign(new Event("close"), { code: 1006 }));
  }
}

function startViewer(onMessage: (message: ServerMessage) => void = vi.fn()) {
  vi.useFakeTimers();
  const sockets: ViewerSocket[] = [];
  vi.stubGlobal("WebSocket", class extends ViewerSocket {
    constructor() { super(); sockets.push(this); }
  });
  vi.stubGlobal("window", { location: new URL("https://share.test/"), setTimeout, clearTimeout });
  const signal = new SignalingClient({ role: "viewer", roomId, clientId: "viewer_client_12345678" }, {
    onMessage, onStatus: vi.fn(), onAccessRequired: vi.fn(), onTerminated: vi.fn(),
  });
  signal.start();
  sockets[0]!.open();
  const authenticated: ServerMessage = JSON.parse(wireSamples.serverMessages.find(
    sample => sample.name === "authenticated-viewer-minimal",
  )!.json);
  return { signal, sockets, authenticated };
}

class FakeClipPeer extends EventTarget {
  static created: FakeClipPeer[] = [];
  connectionState: RTCPeerConnectionState = "new";
  localDescription: RTCSessionDescriptionInit | null = null;
  remoteDescription: RTCSessionDescriptionInit | null = null;
  addIceCandidate = vi.fn(async (_candidate: RTCIceCandidateInit) => {});
  close = vi.fn(() => { this.connectionState = "closed"; });
  constructor(readonly config: RTCConfiguration) {
    super();
    FakeClipPeer.created.push(this);
  }
  async setRemoteDescription(description: RTCSessionDescriptionInit) { this.remoteDescription = description; }
  async createAnswer(): Promise<RTCSessionDescriptionInit> { return { type: "answer", sdp: "v=0 clip answer" }; }
  async setLocalDescription(description: RTCSessionDescriptionInit) { this.localDescription = description; }
  setState(state: RTCPeerConnectionState) {
    this.connectionState = state;
    this.dispatchEvent(new Event("connectionstatechange"));
  }
  openChannel(label = DEBUG_CLIP_CHANNEL) {
    const channel = Object.assign(new EventTarget(), {
      label, binaryType: "blob", readyState: "open",
      close: vi.fn(() => { channel.readyState = "closed"; }),
    });
    this.dispatchEvent(Object.assign(new Event("datachannel"), { channel }));
    return {
      channel,
      send: (data: string | ArrayBuffer) => channel.dispatchEvent(new MessageEvent("message", { data })),
    };
  }
}

describe("host debug clips", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(batchTime);
    FakeClipPeer.created = [];
    stubCanvas();
    vi.stubGlobal("RTCPeerConnection", FakeClipPeer);
    vi.stubGlobal("window", {
      setTimeout, clearTimeout, HTMLIFrameElement: class {},
      localStorage: {
        getItem: (key: string) => storedPreferences.get(key) ?? null,
        setItem: (key: string, value: string) => storedPreferences.set(key, value),
      },
    });
    vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  });

  async function startClipRound() {
    const host = await mountHost();
    await act(() => host.control.onDelayedClip!());
    expect(host.control).toMatchObject({ pendingKind: "clip", pendingDelaySeconds: 2 });
    await act(async () => { vi.advanceTimersByTime(2_000); });
    const [requestId, seconds] = host.request.mock.lastCall!;
    expect(seconds).toBe(5);
    await act(async () => host.current.handleMessage({
      type: "debug-screenshot-started", requestId, targets: [
        { peerId: "clip-peer-alice", displayName: "Alice", supported: true },
        { peerId: "clip-peer-bob", displayName: "Bob", supported: true },
        { peerId: "clip-peer-carol", displayName: "Carol", supported: false },
      ],
    }));
    return { host, requestId };
  }

  const statuses = (control: DebugScreenshotControl) => Object.fromEntries(control.entries.map(entry => [entry.id, entry.status]));

  it("receives a clip over the direct channel and reports each failure by reason", async () => {
    const { host, requestId } = await startClipRound();
    expect(host.control).toMatchObject({ resultsKind: "clip", clipActive: true, resultsOpen: true });
    expect(statuses(host.control)).toEqual({
      "viewer:clip-peer-alice": "recording", "viewer:clip-peer-bob": "recording", "viewer:clip-peer-carol": "legacy-unsupported",
    });

    await act(async () => host.current.handleMessage({
      type: "debug-clip-signal", requestId, peerId: "clip-peer-alice", description: { type: "offer", sdp: "v=0 clip offer" },
    }));
    const [peer] = FakeClipPeer.created;
    expect(peer.config.iceServers).toEqual([{ urls: ["stun:stun.example.test:3478"] }]);
    expect(peer.remoteDescription).toEqual({ type: "offer", sdp: "v=0 clip offer" });
    expect(host.clipSignal).toHaveBeenCalledWith(requestId, { description: { type: "answer", sdp: "v=0 clip answer" } }, "clip-peer-alice");
    const candidate = { candidate: "candidate:1 1 udp 1 192.0.2.1 9 typ host" };
    await act(async () => host.current.handleMessage({ type: "debug-clip-signal", requestId, peerId: "clip-peer-alice", candidate }));
    expect(peer.addIceCandidate).toHaveBeenCalledWith(candidate);

    peer.setState("connected");
    const { channel, send } = peer.openChannel();
    const bytes = new Uint8Array([1, 2, 3, 4, 5]);
    await act(async () => send(JSON.stringify({
      mimeType: "video/mp4;codecs=avc1,opus", bytes: bytes.length, width: 1920, height: 1080, durationMs: 5_020,
      frames: 296, bitsPerSecond: 20_000_000, codec: "video/H264", route: "p2p",
    })));
    expect(host.control.entries.find(entry => entry.id === "viewer:clip-peer-alice")).toMatchObject({ status: "transferring", progress: 0 });
    await act(async () => send(bytes.slice(0, 2).buffer));
    expect(host.control.entries.find(entry => entry.id === "viewer:clip-peer-alice")?.progress).toBe(40);
    await act(async () => send(bytes.slice(2).buffer));
    expect(channel.close).toHaveBeenCalled();
    expect(peer.close).toHaveBeenCalled();
    const [blob, filename] = vi.mocked(downloadBlob).mock.lastCall!;
    expect(new Uint8Array(await blob.arrayBuffer())).toEqual(bytes);
    // The batch time is taken when the countdown ends and recording starts.
    expect(filename).toBe("piik-2026-01-02T03-04-07-678+08-00-r9527-clip-Alice-clip-pee-1920x1080-h264-p2p-5s.mp4");
    expect(host.control.entries.find(entry => entry.id === "viewer:clip-peer-alice")).toMatchObject({
      status: "download-started", durationMs: 5_020, frames: 296, bytes: 5,
    });

    // A late Viewer error cannot undo a received clip.
    await act(async () => host.current.handleMessage({
      type: "debug-screenshot-failed", requestId, peerId: "clip-peer-alice", displayName: "Alice", reason: "upload-failed",
    }));
    expect(host.control.clipActive).toBe(true);
    await act(async () => host.current.handleMessage({
      type: "debug-screenshot-failed", requestId, peerId: "clip-peer-bob", displayName: "Bob", reason: "unsupported",
    }));
    expect(statuses(host.control)).toMatchObject({ "viewer:clip-peer-alice": "download-started", "viewer:clip-peer-bob": "record-unsupported" });
    expect(host.control.clipActive).toBe(false);
  });

  it("tells unreachable Viewers apart from silent ones when the round times out", async () => {
    const { host, requestId } = await startClipRound();
    await act(async () => host.current.handleMessage({
      type: "debug-clip-signal", requestId, peerId: "clip-peer-alice", description: { type: "offer", sdp: "v=0 clip offer" },
    }));
    // Signals for other Viewers or rounds are ignored.
    await act(async () => host.current.handleMessage({
      type: "debug-clip-signal", requestId, peerId: "clip-peer-carol", description: { type: "offer", sdp: "v=0" },
    }));
    await act(async () => host.current.handleMessage({
      type: "debug-clip-signal", requestId: "stale-round_0001", peerId: "clip-peer-bob", description: { type: "offer", sdp: "v=0" },
    }));
    expect(FakeClipPeer.created).toHaveLength(1);
    await act(async () => { vi.advanceTimersByTime(5_000 + 90_000 + 5_000 - 1); });
    expect(host.control.clipActive).toBe(true);
    await act(async () => { vi.advanceTimersByTime(1); });
    expect(statuses(host.control)).toMatchObject({ "viewer:clip-peer-alice": "p2p-failed", "viewer:clip-peer-bob": "timeout" });
    expect(FakeClipPeer.created[0].close).toHaveBeenCalled();
    expect(host.control.clipActive).toBe(false);
  });

  it("reports a failed direct connection immediately and blocks captures while recording", async () => {
    const { host, requestId } = await startClipRound();
    expect(host.control.cooldownSeconds).toBe(10);
    await act(() => host.control.onCapture());
    await act(() => host.control.onDelayedCapture());
    expect(host.request).toHaveBeenCalledTimes(1);
    await act(async () => host.current.handleMessage({
      type: "debug-clip-signal", requestId, peerId: "clip-peer-bob", description: { type: "offer", sdp: "v=0 clip offer" },
    }));
    await act(async () => FakeClipPeer.created[0].setState("failed"));
    expect(statuses(host.control)["viewer:clip-peer-bob"]).toBe("p2p-failed");
    await act(async () => host.current.reset());
    expect(host.control).toMatchObject({ clipActive: false, entries: [] });
  });
});

describe("viewer debug screenshot signaling", () => {
  it("subscribes only after authentication and resubscribes after reconnecting", async () => {
    const { signal, sockets, authenticated } = startViewer();
    const subscription = { type: "subscribe-debug-screenshot" };
    const first = sockets[0]!;
    try {
      signal.enableDebugScreenshot();
      expect(first.sent.map(message => message.type)).toEqual(["authenticate"]);
      first.receive(authenticated);
      expect(first.sent.filter(message => message.type === subscription.type)).toEqual([subscription]);

      first.disconnect();
      await vi.advanceTimersByTimeAsync(800);
      expect(sockets).toHaveLength(2);
      const second = sockets[1]!;
      second.open();
      expect(second.sent.map(message => message.type)).toEqual(["authenticate"]);
      second.receive(authenticated);
      expect(second.sent.filter(message => message.type === subscription.type)).toEqual([subscription]);
    } finally {
      signal.stop();
    }
  });

  it("reports no-frame over signaling when a screenshot request arrives before a decoded frame", async () => {
    const fetch = vi.fn();
    vi.stubGlobal("fetch", fetch);
    vi.stubGlobal("HTMLMediaElement", { HAVE_CURRENT_DATA: 2 });
    const { signal, sockets, authenticated } = startViewer(message => {
      if (message.type === "debug-screenshot-request") void uploader.upload(message);
    });
    const uploader = createViewerDebugScreenshotUpload({
      getVideo: () => video(1),
      readRoute: () => ({}),
      sendFailure: signal.sendDebugScreenshotFailed.bind(signal),
    });
    const socket = sockets[0]!;
    const requestId = "screenshot-round_01";
    try {
      socket.receive(authenticated);
      signal.enableDebugScreenshot();
      expect(socket.sent.at(-1)).toEqual({ type: "subscribe-debug-screenshot" });
      socket.receive({
        type: "debug-screenshot-request", requestId, uploadToken: "AAAAAAAAAAAAAAAAAAAAAA.bbbbbbbbbbbbbbbbbbbbbb",
      });

      expect(socket.sent.at(-1)).toEqual({ type: "debug-screenshot-failed", requestId, reason: "no-frame" });
      expect(fetch).not.toHaveBeenCalled();
    } finally {
      signal.stop();
    }
  });
});

describe("viewer debug clips", () => {
  it("opts into clips only when asked and replays that subscription", () => {
    const { signal, sockets, authenticated } = startViewer();
    const socket = sockets[0]!;
    try {
      socket.receive(authenticated);
      signal.enableDebugScreenshot(true);
      signal.enableDebugScreenshot(false);
      expect(socket.sent.filter(message => message.type === "subscribe-debug-screenshot"))
        .toEqual([{ type: "subscribe-debug-screenshot", clip: true }]);
    } finally {
      signal.stop();
    }
  });

  it.each([
    ["no-frame", video(1)],
    ["unsupported", video()],
  ] as const)("reports %s before opening any connection", async (reason, current) => {
    const isConfigSupported = vi.fn(async () => ({ supported: false }));
    vi.stubGlobal("window", { setTimeout, clearTimeout });
    vi.stubGlobal("HTMLMediaElement", { HAVE_CURRENT_DATA: 2 });
    vi.stubGlobal("HTMLVideoElement", { prototype: { requestVideoFrameCallback: vi.fn() } });
    vi.stubGlobal("HTMLCanvasElement", vi.fn());
    vi.stubGlobal("VideoFrame", vi.fn());
    vi.stubGlobal("VideoEncoder", Object.assign(vi.fn(), { isConfigSupported }));
    vi.stubGlobal("RTCPeerConnection", vi.fn());
    const sendFailure = vi.fn();
    const clip = createViewerDebugClip({
      getVideo: () => current,
      getIceConfig: () => ({ iceServers: [] }),
      readRoute: () => ({}),
      sendSignal: vi.fn(),
      sendFailure,
    });
    await clip.start({ type: "debug-clip-request", requestId: "clip-round_0001", seconds: 5 });
    expect(sendFailure).toHaveBeenCalledWith("clip-round_0001", reason);
    expect(isConfigSupported).toHaveBeenCalledTimes(reason === "unsupported" ? 6 : 0);
    expect(RTCPeerConnection).not.toHaveBeenCalled();
  });
});

describe("debug clip encoding", () => {
  it("rounds dimensions up and selects an AVC level for both picture size and bitrate", async () => {
    const support = vi.fn(async (_config: VideoEncoderConfig) => ({ supported: true }));
    expect(await pickClipEncoderConfig(1919, 1079, 20_000_000, support)).toEqual({
      codec: "avc1.640028", width: 1920, height: 1080, bitrate: 20_000_000,
      hardwareAcceleration: "prefer-hardware", avc: { format: "avc" },
    });
    expect(await pickClipEncoderConfig(1920, 1080, 25_000_000, support)).toMatchObject({ codec: "avc1.640029" });
    expect(await pickClipEncoderConfig(2560, 1440, 20_000_000, support)).toMatchObject({ codec: "avc1.640032" });
  });

  it("tries High, Main and Constrained Baseline in hardware before retrying without a hardware preference", async () => {
    const support = vi.fn(async (config: VideoEncoderConfig) => ({
      supported: config.hardwareAcceleration === "no-preference" && config.codec === "avc1.4d0028",
    }));
    expect(await pickClipEncoderConfig(1920, 1080, 20_000_000, support)).toMatchObject({
      codec: "avc1.4d0028", hardwareAcceleration: "no-preference",
    });
    expect(support.mock.calls.map(([config]) => [config.codec, config.hardwareAcceleration])).toEqual([
      ["avc1.640028", "prefer-hardware"], ["avc1.4d0028", "prefer-hardware"], ["avc1.424028", "prefer-hardware"],
      ["avc1.640028", "no-preference"], ["avc1.4d0028", "no-preference"],
    ]);
  });

  it("checks Constrained Baseline first on WebKit", async () => {
    vi.stubGlobal("navigator", { vendor: "Apple Computer, Inc.", userAgent: "AppleWebKit Safari" });
    const support = vi.fn(async (_config: VideoEncoderConfig) => ({ supported: true }));
    expect(await pickClipEncoderConfig(1920, 1080, 20_000_000, support)).toMatchObject({
      codec: "avc1.424028", hardwareAcceleration: "prefer-hardware",
    });
    expect(support).toHaveBeenCalledTimes(1);
  });

  it("uses the received bitrate within the clip limits", () => {
    expect([undefined, 0, 500, 12_000, 40_000].map(clipBitsPerSecond))
      .toEqual([8_000_000, 8_000_000, 2_000_000, 12_000_000, 25_000_000]);
  });
});

describe("debug clip transfer", () => {
  function channelPair() {
    const make = () => Object.assign(new EventTarget(), {
      binaryType: "blob", readyState: "open", bufferedAmount: 0, bufferedAmountLowThreshold: 0,
      send: vi.fn(), close: vi.fn(),
    });
    const sender = make();
    const receiver = make();
    sender.send.mockImplementation((data: string | ArrayBuffer) => {
      queueMicrotask(() => receiver.dispatchEvent(new MessageEvent("message", { data })));
    });
    receiver.close.mockImplementation(() => {
      for (const end of [sender, receiver]) {
        end.readyState = "closed";
        end.dispatchEvent(new Event("close"));
      }
    });
    return { sender: sender as unknown as RTCDataChannel, receiver: receiver as unknown as RTCDataChannel };
  }

  const header = (bytes: number) => ({
    mimeType: "video/mp4;codecs=avc1.640028,mp4a.40.2", bytes, width: 1280, height: 720, durationMs: 15_004, frames: 880,
    bitsPerSecond: 8_000_000, route: "sfu" as const,
  });

  it("sends the file in chunks and finishes when the Host closes the channel on receipt", async () => {
    const { sender, receiver } = channelPair();
    const file = new Blob([new Uint8Array(150_000).map((_, index) => index % 251)]);
    const progress: number[] = [];
    const received = receiveClip(receiver, { signal: new AbortController().signal, onHeader: vi.fn(), onProgress: bytes => progress.push(bytes) });
    await sendClip(sender, header(file.size), file, new AbortController().signal);
    const { header: got, blob } = await received;
    expect(got).toEqual(header(file.size));
    expect(progress).toEqual([65_536, 131_072, 150_000]);
    expect(new Uint8Array(await blob.arrayBuffer())).toEqual(new Uint8Array(await file.arrayBuffer()));
    expect(blob.type).toBe(header(file.size).mimeType);
  });

  it.each([
    ["an invalid header", (send: (data: string | ArrayBuffer) => void) => send(JSON.stringify({ ...header(4), bytes: 0 }))],
    ["more bytes than announced", (send: (data: string | ArrayBuffer) => void) => {
      send(JSON.stringify(header(4)));
      send(new Uint8Array(5).buffer);
    }],
  ])("rejects %s", async (_name, deliver) => {
    const { receiver } = channelPair();
    const received = receiveClip(receiver, { signal: new AbortController().signal, onHeader: vi.fn(), onProgress: vi.fn() });
    deliver(data => receiver.dispatchEvent(new MessageEvent("message", { data })));
    await expect(received).rejects.toThrow();
    expect(receiver.close).toHaveBeenCalled();
  });

  it("names the file after the Viewer, its stream and the clip length", () => {
    expect(buildClipFilename({
      timestamp: batchStamp, roomId, displayName: "Mika / 观众", peerId: "peer_0123456789",
      header: { width: 2560, height: 1440, codec: "video/H264", route: "agora" }, seconds: 15,
    })).toBe(`${batchPrefix}clip-Mika 观众-peer_012-2560x1440-h264-agora-15s.mp4`);
  });
});
