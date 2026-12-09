import { useLayoutEffect, useRef, useState } from "react";
import type { IceConfig, ServerMessage } from "../../shared/protocol";
import type { DebugCaptureKind, DebugScreenshotControl, DebugScreenshotEntry } from "../components/living/DebugScreenshotPopover";
import { debugError, debugEvent } from "../lib/debug";
import { downloadBlob } from "../lib/download";
import { createOpaqueId } from "../lib/opaque-id";
import { sitePath } from "../lib/site-path";
import {
  debugClipSecondsSchema,
  debugScreenshotDelaySecondsSchema,
  readRoomPreferences,
  saveRoomPreferences,
} from "../lib/room-preferences";
import type { SignalingClient } from "../lib/signaling";
import { formatUtc8FilenameStamp } from "../lib/utc8";
import type { NativeClient } from "../native/client";
import { DEBUG_CLIP_CHANNEL, DEBUG_CLIP_TRANSFER_MS, buildClipFilename, receiveClip } from "./video-clip";
import { buildScreenshotFilename, captureVideoFramePng, fetchDebugScreenshotPng, hasScreenshotFrame } from "./video-screenshot";

const COOLDOWN_MS = 5_000;
const VIEWER_WAIT_MS = 10_000;
// The Viewer's request travels through signaling before its recording starts.
const CLIP_SIGNAL_SLACK_MS = 5_000;

type CaptureSignal = Pick<SignalingClient, "requestDebugScreenshot" | "sendDebugClipSignal">;

interface CaptureContext {
  roomId: string;
  video: HTMLVideoElement | null;
  signal: CaptureSignal | null;
  native: { client: NativeClient | null; shareId: string | null } | null;
  iceConfig?: IceConfig | null;
}

interface ClipReceiver {
  connection: RTCPeerConnection;
  connected: boolean;
}

interface ClipRound {
  seconds: number;
  iceConfig: IceConfig | null;
  signal: CaptureSignal | null;
  names: Map<string, string>;
  receivers: Map<string, ClipReceiver>;
}

interface ScreenshotBatch {
  requestId: string;
  roomId: string;
  timestamp: string;
  nativeCapture: boolean;
  abort: AbortController;
  /** Viewer entries that have not reached a final status. */
  waitingViewers: Set<string>;
  viewerTimeout?: number;
  started: boolean;
  clip: ClipRound | null;
}

type HostScreenshotMessage = Extract<ServerMessage, {
  type: "debug-screenshot-started" | "debug-screenshot-ready" | "debug-screenshot-failed" | "debug-screenshot-rejected" |
    "debug-clip-signal";
}>;
type ReadyScreenshot = Extract<HostScreenshotMessage, { type: "debug-screenshot-ready" }>;
type ViewerFailure = Extract<HostScreenshotMessage, { type: "debug-screenshot-failed" }>["reason"];
type DownloadedFrame = Omit<Partial<DebugScreenshotEntry>, "id" | "role" | "status"> & { blob: Blob; filename: string };

function failureStatus(clip: boolean, reason: ViewerFailure): DebugScreenshotEntry["status"] {
  switch (reason) {
    case "no-frame": return "no-frame";
    case "disconnected": return "disconnected";
    case "unsupported": return "record-unsupported";
    case "p2p-failed": return "p2p-failed";
    case "capture-failed": return clip ? "record-failed" : "failed";
    case "upload-failed": return clip ? "transfer-failed" : "failed";
  }
}

function cancelBatch(batch: ScreenshotBatch | null) {
  if (!batch) return;
  batch.abort.abort();
  window.clearTimeout(batch.viewerTimeout);
}

export function useDebugScreenshotDelay(enabled: boolean, isCoolingDown: () => boolean,
  capture: (kind: DebugCaptureKind) => void) {
  const [delaySeconds, setDelaySeconds] = useState(() => readRoomPreferences().debugScreenshotDelaySeconds);
  const [pendingDelaySeconds, setPendingDelaySeconds] = useState(0);
  const [pendingKind, setPendingKind] = useState<DebugCaptureKind>("frame");
  const delayTimer = useRef<number | undefined>(undefined);
  const captureIfReady = (kind: DebugCaptureKind) => {
    if (enabled && !isCoolingDown()) capture(kind);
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

  /** Starts a countdown for kind, or cancels the countdown already running. */
  function onDelayedCapture(kind: DebugCaptureKind = "frame") {
    if (!enabled) return;
    if (delayTimer.current !== undefined) {
      cancelDelay();
      debugEvent("debug-screenshot", "delayed-canceled", { remainingSeconds: pendingDelaySeconds, kind: pendingKind });
      return;
    }
    if (isCoolingDown()) return;
    const deadline = Date.now() + delaySeconds * 1_000;
    setPendingKind(kind);
    function tick() {
      const remaining = Math.max(0, deadline - Date.now());
      setPendingDelaySeconds(Math.ceil(remaining / 1_000));
      if (remaining === 0) {
        delayTimer.current = undefined;
        captureIfReadyRef.current(kind);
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

  const onCapture = () => { if (delayTimer.current === undefined) captureIfReady("frame"); };
  return {
    delaySeconds, pendingDelaySeconds, pendingKind, onCapture, onChangeDelaySeconds,
    onDelayedCapture: () => onDelayedCapture("frame"),
    onDelayedClip: () => onDelayedCapture("clip"),
    cancelDelay,
  };
}

export function useHostDebugScreenshot(enabled: boolean, getCaptureContext: () => CaptureContext | null) {
  const [entries, setEntries] = useState<readonly DebugScreenshotEntry[]>([]);
  const [noViewers, setNoViewers] = useState(false);
  const [resultsOpen, setResultsOpen] = useState(false);
  const [cooldownSeconds, setCooldownSeconds] = useState(0);
  const [resultsKind, setResultsKind] = useState<DebugCaptureKind>("frame");
  const [clipActive, setClipActive] = useState(false);
  const [clipSeconds, setClipSeconds] = useState(() => readRoomPreferences().debugClipSeconds);
  const batchRef = useRef<ScreenshotBatch | null>(null);
  const cooldownUntil = useRef(0);
  const cooldownTimer = useRef<number | undefined>(undefined);
  const clipActiveRef = useRef(false);
  const { cancelDelay, ...delayControl } = useDebugScreenshotDelay(
    enabled, () => Date.now() < cooldownUntil.current || clipActiveRef.current,
    kind => (kind === "clip" ? captureClip() : capture()),
  );

  function setClipRunning(running: boolean) {
    clipActiveRef.current = running;
    setClipActive(running);
  }

  function clearRequests() {
    cancelBatch(batchRef.current);
    batchRef.current = null;
    window.clearTimeout(cooldownTimer.current);
    cooldownTimer.current = undefined;
    cooldownUntil.current = 0;
    clipActiveRef.current = false;
  }
  useLayoutEffect(() => clearRequests, []);

  function reset() {
    clearRequests();
    cancelDelay();
    setEntries([]);
    setNoViewers(false);
    setResultsOpen(false);
    setCooldownSeconds(0);
    setClipActive(false);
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

  function updateEntry(batch: ScreenshotBatch, id: string, update: Partial<DebugScreenshotEntry>, log = true) {
    if (batch.abort.signal.aborted) return;
    setEntries(current => current.map(entry => entry.id === id ? { ...entry, ...update } : entry));
    if (log) debugEvent("debug-screenshot", "entry-updated", { requestId: batch.requestId, status: update.status });
  }

  function saveFrame(batch: ScreenshotBatch, id: string, frame: DownloadedFrame) {
    if (batch.abort.signal.aborted) return;
    downloadBlob(frame.blob, frame.filename);
    updateEntry(batch, id, { ...frame, status: "download-started" });
  }

  /** Marks one Viewer final; a clip round ends when none remains. */
  function finishViewer(batch: ScreenshotBatch, id: string): boolean {
    if (!batch.waitingViewers.delete(id)) return false;
    batch.clip?.receivers.get(id)?.connection.close();
    if (batch.started && batch.waitingViewers.size === 0) {
      window.clearTimeout(batch.viewerTimeout);
      if (batch.clip && batchRef.current === batch) setClipRunning(false);
    }
    return true;
  }

  function failViewer(batch: ScreenshotBatch, id: string, status: DebugScreenshotEntry["status"]) {
    if (finishViewer(batch, id)) updateEntry(batch, id, { status, progress: undefined });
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
      const blob = await fetchDebugScreenshotPng(sitePath("/api/debug-screenshot"), downloadToken, batch.abort.signal);
      const filename = buildScreenshotFilename({
        roomId, timestamp, width, height, kind: "viewer", nativeCapture, displayName, peerId, codec, route,
      });
      saveFrame(batch, `viewer:${peerId}`, { width, height, codec, route, colorSpace, blob, filename });
    } catch {
      updateEntry(batch, `viewer:${peerId}`, { status: "failed" });
    }
  }

  /** Answers one Viewer's clip offer and collects the file from its data channel. */
  async function openClipReceiver(batch: ScreenshotBatch, clip: ClipRound, peerId: string,
    offer: RTCSessionDescriptionInit) {
    const id = `viewer:${peerId}`;
    let connection: RTCPeerConnection;
    try {
      connection = new RTCPeerConnection({ iceServers: clip.iceConfig?.iceServers ?? [] });
    } catch {
      failViewer(batch, id, "p2p-failed");
      return;
    }
    const receiver: ClipReceiver = { connection, connected: false };
    clip.receivers.set(id, receiver);
    batch.abort.signal.addEventListener("abort", () => connection.close(), { once: true });
    connection.addEventListener("icecandidate", ({ candidate }) => {
      if (candidate && batch.waitingViewers.has(id)) {
        clip.signal?.sendDebugClipSignal(batch.requestId, { candidate: candidate.toJSON() }, peerId);
      }
    });
    connection.addEventListener("connectionstatechange", () => {
      if (connection.connectionState === "connected") receiver.connected = true;
      if (connection.connectionState === "failed") failViewer(batch, id, receiver.connected ? "transfer-failed" : "p2p-failed");
    });
    connection.addEventListener("datachannel", ({ channel }) => {
      if (channel.label !== DEBUG_CLIP_CHANNEL) {
        channel.close();
        return;
      }
      void receiveViewerClip(batch, clip, peerId, channel);
    });
    try {
      await connection.setRemoteDescription(offer);
      const answer = await connection.createAnswer();
      await connection.setLocalDescription(answer);
      if (batch.waitingViewers.has(id)) {
        clip.signal?.sendDebugClipSignal(batch.requestId, { description: connection.localDescription ?? answer }, peerId);
      }
    } catch (error) {
      debugError("debug-screenshot", "clip-answer-failed", error, { requestId: batch.requestId });
      failViewer(batch, id, "p2p-failed");
    }
  }

  async function receiveViewerClip(batch: ScreenshotBatch, clip: ClipRound, peerId: string, channel: RTCDataChannel) {
    const id = `viewer:${peerId}`;
    let total = 0;
    let shownPercent = -1;
    try {
      const { header, blob } = await receiveClip(channel, {
        signal: batch.abort.signal,
        onHeader: ({ bytes, width, height, codec, route, durationMs, frames }) => {
          total = bytes;
          updateEntry(batch, id, { status: "transferring", progress: 0, bytes, width, height, codec, route, durationMs, frames });
        },
        onProgress: received => {
          const percent = Math.floor(received * 100 / total);
          if (percent === shownPercent) return;
          shownPercent = percent;
          updateEntry(batch, id, { progress: percent }, false);
        },
      });
      const filename = buildClipFilename({
        timestamp: batch.timestamp, roomId: batch.roomId, displayName: clip.names.get(id) ?? "", peerId, header,
        seconds: clip.seconds,
      });
      if (!finishViewer(batch, id)) return;
      debugEvent("debug-screenshot", "clip-received", {
        requestId: batch.requestId, bytes: header.bytes, durationMs: header.durationMs, frames: header.frames,
      });
      saveFrame(batch, id, { blob, filename, progress: undefined });
    } catch {
      failViewer(batch, id, "transfer-failed");
    }
  }

  function handleMessage(message: HostScreenshotMessage) {
    const batch = batchRef.current;
    if (!batch || message.requestId !== batch.requestId) return;
    switch (message.type) {
      case "debug-screenshot-started": {
        batch.started = true;
        const viewers = message.targets.map(({ peerId, displayName, supported }): DebugScreenshotEntry => {
          const id = `viewer:${peerId}`;
          if (supported) batch.waitingViewers.add(id);
          batch.clip?.names.set(id, displayName);
          return {
            id, role: "viewer", viewerName: displayName,
            status: !supported ? "legacy-unsupported" : batch.clip ? "recording" : "waiting",
          };
        });
        setNoViewers(viewers.length === 0);
        setEntries(current => [...current, ...viewers]);
        debugEvent("debug-screenshot", "started", { requestId: batch.requestId, viewers: viewers.length, clip: !!batch.clip });
        if (batch.clip) {
          if (batch.waitingViewers.size === 0) {
            window.clearTimeout(batch.viewerTimeout);
            setClipRunning(false);
          }
        } else if (batch.waitingViewers.size > 0) {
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
        if (batch.clip) {
          // A clip round has no local entries to show without its Viewers.
          window.clearTimeout(batch.viewerTimeout);
          setClipRunning(false);
          setResultsOpen(false);
        }
        debugEvent("debug-screenshot", "rejected", {
          requestId: batch.requestId, reason: message.reason, retryAfterMs: message.retryAfterMs,
        });
        break;
      case "debug-screenshot-ready":
        if (batch.clip) break;
        // A screenshot that arrives after the wait still downloads.
        finishViewer(batch, `viewer:${message.peerId}`);
        void receiveViewerFrame(batch, message);
        break;
      case "debug-screenshot-failed": {
        const id = `viewer:${message.peerId}`;
        if (batch.clip) {
          // A received clip stays final even if the Viewer reports a late error.
          failViewer(batch, id, failureStatus(true, message.reason));
          break;
        }
        finishViewer(batch, id);
        updateEntry(batch, id, { status: failureStatus(false, message.reason) });
        break;
      }
      case "debug-clip-signal": {
        const clip = batch.clip;
        const id = `viewer:${message.peerId}`;
        if (!clip || !message.peerId || !batch.waitingViewers.has(id)) break;
        const receiver = clip.receivers.get(id);
        if (message.description?.type === "offer" && !receiver) {
          void openClipReceiver(batch, clip, message.peerId, message.description);
        } else if (message.candidate && receiver) {
          receiver.connection.addIceCandidate(message.candidate).catch(() => {});
        }
        break;
      }
    }
  }

  function startBatch(clip: ClipRound | null, nativeCapture: boolean, roomId: string): ScreenshotBatch {
    cancelBatch(batchRef.current);
    const now = Date.now();
    const batch: ScreenshotBatch = {
      requestId: createOpaqueId(), roomId, timestamp: formatUtc8FilenameStamp(now),
      nativeCapture, abort: new AbortController(), waitingViewers: new Set(), started: false, clip,
    };
    batchRef.current = batch;
    updateCooldown(now + COOLDOWN_MS + (clip ? clip.seconds * 1_000 : 0));
    setResultsKind(clip ? "clip" : "frame");
    setNoViewers(false);
    setResultsOpen(true);
    return batch;
  }

  function capture() {
    const context = getCaptureContext();
    if (!context) return;
    const { roomId, video, signal, native } = context;
    const batch = startBatch(null, native !== null, roomId);
    setClipRunning(false);
    setEntries(native ? [
      { id: "host-source", role: "host-source", status: "waiting" },
      { id: "host-preview", role: "host-preview", status: "waiting" },
    ] : [{ id: "host-source", role: "host-source", sourceKind: "browser", status: "waiting" }]);
    const sent = signal?.requestDebugScreenshot(batch.requestId) === true;
    debugEvent("debug-screenshot", "requested", { requestId: batch.requestId, sent, native: batch.nativeCapture });
    void captureVideo(batch, video);
    if (native) void captureNative(batch, native);
  }

  function captureClip() {
    const context = getCaptureContext();
    if (!context) return;
    const { roomId, signal, iceConfig = null } = context;
    const seconds = clipSeconds;
    const clip: ClipRound = { seconds, iceConfig, signal, names: new Map(), receivers: new Map() };
    const batch = startBatch(clip, false, roomId);
    setEntries([]);
    setClipRunning(true);
    // Whatever has not arrived by now will not: a connected Viewer timed out,
    // an unconnected one could not reach this browser directly.
    batch.viewerTimeout = window.setTimeout(() => {
      for (const id of [...batch.waitingViewers]) {
        const receiver = clip.receivers.get(id);
        failViewer(batch, id, receiver && !receiver.connected ? "p2p-failed" : "timeout");
      }
      batch.started = true;
      if (batchRef.current === batch) setClipRunning(false);
    }, seconds * 1_000 + DEBUG_CLIP_TRANSFER_MS + CLIP_SIGNAL_SLACK_MS);
    const sent = signal?.requestDebugScreenshot(batch.requestId, seconds) === true;
    debugEvent("debug-screenshot", "clip-requested", { requestId: batch.requestId, sent, seconds });
    if (!sent) {
      window.clearTimeout(batch.viewerTimeout);
      setClipRunning(false);
    }
  }

  function onChangeClipSeconds(seconds: number) {
    const value = debugClipSecondsSchema.parse(seconds);
    setClipSeconds(value);
    saveRoomPreferences({ debugClipSeconds: value });
  }

  const control: DebugScreenshotControl | undefined = enabled ? {
    ...delayControl, cooldownSeconds, resultsOpen, entries, noViewers, resultsKind, clipActive, clipSeconds,
    onChangeClipSeconds,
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
