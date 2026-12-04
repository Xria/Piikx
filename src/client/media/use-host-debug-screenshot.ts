import { useLayoutEffect, useRef, useState } from "react";
import type { ServerMessage } from "../../shared/protocol";
import type { DebugScreenshotControl, DebugScreenshotEntry } from "../components/living/DebugScreenshotPopover";
import { debugError, debugEvent } from "../lib/debug";
import { downloadBlob } from "../lib/download";
import { createOpaqueId } from "../lib/opaque-id";
import { debugScreenshotDelaySecondsSchema, readRoomPreferences, saveRoomPreferences } from "../lib/room-preferences";
import type { SignalingClient } from "../lib/signaling";
import { formatUtc8FilenameStamp } from "../lib/utc8";
import type { NativeClient } from "../native/client";
import { buildScreenshotFilename, captureVideoFramePng, fetchDebugScreenshotPng, hasScreenshotFrame } from "./video-screenshot";

const COOLDOWN_MS = 5_000;
const VIEWER_WAIT_MS = 10_000;

interface CaptureContext {
  roomId: string;
  video: HTMLVideoElement | null;
  signal: Pick<SignalingClient, "requestDebugScreenshot"> | null;
  native: { client: NativeClient | null; shareId: string | null } | null;
}

interface ScreenshotBatch {
  requestId: string;
  roomId: string;
  timestamp: string;
  nativeCapture: boolean;
  abort: AbortController;
  waitingViewers: Set<string>;
  viewerTimeout?: number;
}

type HostScreenshotMessage = Extract<ServerMessage, {
  type: "debug-screenshot-started" | "debug-screenshot-ready" | "debug-screenshot-failed" | "debug-screenshot-rejected";
}>;
type ReadyScreenshot = Extract<HostScreenshotMessage, { type: "debug-screenshot-ready" }>;
type DownloadedFrame = Omit<Partial<DebugScreenshotEntry>, "id" | "role" | "status"> & { blob: Blob; filename: string };

function cancelBatch(batch: ScreenshotBatch | null) {
  if (!batch) return;
  batch.abort.abort();
  window.clearTimeout(batch.viewerTimeout);
}

export function useDebugScreenshotDelay(enabled: boolean, isCoolingDown: () => boolean, capture: () => void) {
  const [delaySeconds, setDelaySeconds] = useState(() => readRoomPreferences().debugScreenshotDelaySeconds);
  const [pendingDelaySeconds, setPendingDelaySeconds] = useState(0);
  const delayTimer = useRef<number | undefined>(undefined);
  const captureIfReady = () => {
    if (enabled && !isCoolingDown()) capture();
  };
  const captureIfReadyRef = useRef(captureIfReady);
  useLayoutEffect(() => { captureIfReadyRef.current = captureIfReady; });

  function clearDelayTimer() {
    window.clearTimeout(delayTimer.current);
    delayTimer.current = undefined;
  }
  function cancelDelay() {
    clearDelayTimer();
    setPendingDelaySeconds(0);
  }
  useLayoutEffect(() => {
    if (!enabled) setPendingDelaySeconds(0);
    return clearDelayTimer;
  }, [enabled]);

  function onDelayedCapture() {
    if (!enabled) return;
    if (delayTimer.current !== undefined) {
      cancelDelay();
      debugEvent("debug-screenshot", "delayed-canceled", { remainingSeconds: pendingDelaySeconds });
      return;
    }
    if (isCoolingDown()) return;
    const deadline = Date.now() + delaySeconds * 1_000;
    function tick() {
      const remaining = Math.max(0, deadline - Date.now());
      setPendingDelaySeconds(Math.ceil(remaining / 1_000));
      if (remaining === 0) {
        delayTimer.current = undefined;
        captureIfReadyRef.current();
        return;
      }
      delayTimer.current = window.setTimeout(tick, remaining % 1_000 || 1_000);
    }
    tick();
  }

  function onChangeDelaySeconds(seconds: number) {
    const value = debugScreenshotDelaySecondsSchema.parse(seconds);
    setDelaySeconds(value);
    saveRoomPreferences({ debugScreenshotDelaySeconds: value });
  }

  const onCapture = () => { if (delayTimer.current === undefined) captureIfReady(); };
  return { delaySeconds, pendingDelaySeconds, onCapture, onChangeDelaySeconds, onDelayedCapture, cancelDelay };
}

export function useHostDebugScreenshot(enabled: boolean, getCaptureContext: () => CaptureContext | null) {
  const [entries, setEntries] = useState<readonly DebugScreenshotEntry[]>([]);
  const [noViewers, setNoViewers] = useState(false);
  const [resultsOpen, setResultsOpen] = useState(false);
  const [cooldownSeconds, setCooldownSeconds] = useState(0);
  const batchRef = useRef<ScreenshotBatch | null>(null);
  const cooldownUntil = useRef(0);
  const cooldownTimer = useRef<number | undefined>(undefined);
  const { cancelDelay, ...delayControl } = useDebugScreenshotDelay(enabled, () => Date.now() < cooldownUntil.current, capture);

  function clearRequests() {
    cancelBatch(batchRef.current);
    batchRef.current = null;
    window.clearTimeout(cooldownTimer.current);
    cooldownTimer.current = undefined;
    cooldownUntil.current = 0;
  }
  useLayoutEffect(() => clearRequests, []);

  function reset() {
    clearRequests();
    cancelDelay();
    setEntries([]);
    setNoViewers(false);
    setResultsOpen(false);
    setCooldownSeconds(0);
  }

  function updateCooldown(until: number) {
    window.clearTimeout(cooldownTimer.current);
    cooldownUntil.current = until;
    function tick() {
      const remaining = Math.max(0, until - Date.now());
      setCooldownSeconds(Math.ceil(remaining / 1_000));
      cooldownTimer.current = remaining > 0 ? window.setTimeout(tick, remaining % 1_000 || 1_000) : undefined;
    }
    tick();
  }

  function updateEntry(batch: ScreenshotBatch, id: string, update: Partial<DebugScreenshotEntry>) {
    if (batch.abort.signal.aborted) return;
    setEntries(current => current.map(entry => entry.id === id ? { ...entry, ...update } : entry));
    debugEvent("debug-screenshot", "entry-updated", { requestId: batch.requestId, status: update.status });
  }

  function saveFrame(batch: ScreenshotBatch, id: string, frame: DownloadedFrame) {
    if (batch.abort.signal.aborted) return;
    downloadBlob(frame.blob, frame.filename);
    updateEntry(batch, id, { ...frame, status: "download-started" });
  }

  async function captureVideo(batch: ScreenshotBatch, video: HTMLVideoElement | null) {
    const id = batch.nativeCapture ? "host-preview" : "host-source";
    if (!hasScreenshotFrame(video)) {
      updateEntry(batch, id, { status: "no-frame" });
      return;
    }
    try {
      const frame = await captureVideoFramePng(video);
      if (!frame) {
        updateEntry(batch, id, { status: "failed" });
        return;
      }
      const { roomId, timestamp } = batch;
      const { width, height } = frame;
      const filename = buildScreenshotFilename(batch.nativeCapture
        ? { roomId, timestamp, width, height, kind: "host-preview" }
        : { roomId, timestamp, width, height, kind: "host-source", source: "browser" });
      saveFrame(batch, id, { ...frame, filename });
    } catch {
      updateEntry(batch, id, { status: "failed" });
    }
  }

  async function captureNative(batch: ScreenshotBatch, { client, shareId }: NonNullable<CaptureContext["native"]>) {
    if (!client?.health.nativeMedia.debugSnapshot) {
      updateEntry(batch, "host-source", { status: "app-unsupported" });
      return;
    }
    if (!shareId) {
      updateEntry(batch, "host-source", { status: "source-unavailable" });
      return;
    }
    try {
      const { blob, width, height, hdr } = await client.captureDebugSnapshot(shareId, batch.abort.signal);
      const sourceKind = hdr ? "hdr" : "sdr";
      const { roomId, timestamp } = batch;
      const filename = buildScreenshotFilename({ roomId, timestamp, width, height, kind: "host-source", source: sourceKind });
      saveFrame(batch, "host-source", { blob, width, height, filename, sourceKind });
    } catch (error) {
      debugError("debug-screenshot", "native-snapshot-failed", error, { requestId: batch.requestId });
      updateEntry(batch, "host-source", { status: "source-unavailable" });
    }
  }

  async function receiveViewerFrame(batch: ScreenshotBatch, message: ReadyScreenshot) {
    const { width, height, codec, route, colorSpace, displayName, peerId, downloadToken } = message;
    const { roomId, timestamp, nativeCapture } = batch;
    try {
      const blob = await fetchDebugScreenshotPng("/api/debug-screenshot", downloadToken, batch.abort.signal);
      const filename = buildScreenshotFilename({
        roomId, timestamp, width, height, kind: "viewer", nativeCapture, displayName, peerId, codec, route,
      });
      saveFrame(batch, `viewer:${peerId}`, { width, height, codec, route, colorSpace, blob, filename });
    } catch {
      updateEntry(batch, `viewer:${peerId}`, { status: "failed" });
    }
  }

  function handleMessage(message: HostScreenshotMessage) {
    const batch = batchRef.current;
    if (!batch || message.requestId !== batch.requestId) return;
    switch (message.type) {
      case "debug-screenshot-started": {
        const viewers = message.targets.map(({ peerId, displayName, supported }): DebugScreenshotEntry => {
          const id = `viewer:${peerId}`;
          if (supported) batch.waitingViewers.add(id);
          return { id, role: "viewer", viewerName: displayName, status: supported ? "waiting" : "legacy-unsupported" };
        });
        setNoViewers(viewers.length === 0);
        setEntries(current => [...current, ...viewers]);
        debugEvent("debug-screenshot", "started", { requestId: batch.requestId, viewers: viewers.length });
        if (batch.waitingViewers.size > 0) {
          batch.viewerTimeout = window.setTimeout(() => {
            const timedOut = new Set(batch.waitingViewers);
            batch.waitingViewers.clear();
            setEntries(current => current.map(entry => timedOut.has(entry.id) && entry.status === "waiting"
              ? { ...entry, status: "timeout" } : entry));
            debugEvent("debug-screenshot", "viewer-timeout", { requestId: batch.requestId, viewers: timedOut.size });
          }, VIEWER_WAIT_MS);
        }
        break;
      }
      case "debug-screenshot-rejected":
        if (message.reason === "cooldown" && message.retryAfterMs !== undefined) {
          updateCooldown(Date.now() + message.retryAfterMs);
        }
        debugEvent("debug-screenshot", "rejected", {
          requestId: batch.requestId, reason: message.reason, retryAfterMs: message.retryAfterMs,
        });
        break;
      case "debug-screenshot-ready":
      case "debug-screenshot-failed": {
        const id = `viewer:${message.peerId}`;
        batch.waitingViewers.delete(id);
        if (batch.waitingViewers.size === 0) window.clearTimeout(batch.viewerTimeout);
        if (message.type === "debug-screenshot-ready") void receiveViewerFrame(batch, message);
        else updateEntry(batch, id, { status: message.reason === "no-frame" ? "no-frame" : "failed" });
        break;
      }
    }
  }

  function capture() {
    const context = getCaptureContext();
    if (!context) return;
    cancelBatch(batchRef.current);
    const { roomId, video, signal, native } = context;
    const now = Date.now();
    const batch: ScreenshotBatch = {
      requestId: createOpaqueId(), roomId, timestamp: formatUtc8FilenameStamp(now),
      nativeCapture: native !== null, abort: new AbortController(), waitingViewers: new Set(),
    };
    batchRef.current = batch;
    updateCooldown(now + COOLDOWN_MS);
    setNoViewers(false);
    setEntries(native ? [
      { id: "host-source", role: "host-source", status: "waiting" },
      { id: "host-preview", role: "host-preview", status: "waiting" },
    ] : [{ id: "host-source", role: "host-source", sourceKind: "browser", status: "waiting" }]);
    setResultsOpen(true);
    const sent = signal?.requestDebugScreenshot(batch.requestId) === true;
    debugEvent("debug-screenshot", "requested", { requestId: batch.requestId, sent, native: batch.nativeCapture });
    void captureVideo(batch, video);
    if (native) void captureNative(batch, native);
  }

  const control: DebugScreenshotControl | undefined = enabled ? {
    ...delayControl, cooldownSeconds, resultsOpen, entries, noViewers,
    onToggleResults: () => setResultsOpen(open => !open),
    onCloseResults: () => setResultsOpen(false),
    onRedownload: id => {
      const entry = entries.find(item => item.id === id);
      if (!entry?.blob || !entry.filename) return;
      downloadBlob(entry.blob, entry.filename);
      debugEvent("debug-screenshot", "redownload", { requestId: batchRef.current?.requestId, role: entry.role });
    },
  } : undefined;
  return { control, handleMessage, reset };
}
