import { useLayoutEffect, useRef, useState } from "react";
import type { ServerMessage } from "../../shared/protocol";
import { debugEvent } from "./debug";
import { createOpaqueId } from "./opaque-id";

const COOLDOWN_MS = 30_000;
const START_WAIT_MS = 10_000;
const VIEWER_WAIT_MS = 35_000;

export type ViewerReportEntryStatus = "waiting" | "saved" | "debug-disabled" | "unsupported" |
  "failed" | "disconnected" | "timeout";

export interface ViewerReportEntry {
  id: string;
  peerId: string;
  viewerName: string;
  status: ViewerReportEntryStatus;
  filename?: string;
  savedAt?: string;
}

export interface HostViewerReportsControl {
  connected: boolean;
  requesting: boolean;
  cooldownSeconds: number;
  hasRound: boolean;
  entries: readonly ViewerReportEntry[];
  rejection: "unavailable" | "disconnected" | "timeout" | null;
  onCollect: () => void;
}

type ViewerReportMessage = Extract<ServerMessage, {
  type: "viewer-report-started" | "viewer-report-rejected" | "viewer-report-saved" | "viewer-report-failed";
}>;

export function useHostViewerReports(enabled: boolean, connected: boolean, requestReports: (requestId: string) => boolean) {
  const [requesting, setRequesting] = useState(false);
  const [cooldownSeconds, setCooldownSeconds] = useState(0);
  const [hasRound, setHasRound] = useState(false);
  const [entries, setEntries] = useState<ViewerReportEntry[]>([]);
  const [rejection, setRejection] = useState<HostViewerReportsControl["rejection"]>(null);
  const pendingRequestId = useRef<string | null>(null);
  const activeBatch = useRef<{ requestId: string; waitingViewers: Set<string> } | null>(null);
  const cooldownUntil = useRef(0);
  const startTimer = useRef<number | undefined>(undefined);
  const waitTimer = useRef<number | undefined>(undefined);
  const cooldownTimer = useRef<number | undefined>(undefined);

  function clearPendingRequest() {
    pendingRequestId.current = null;
    window.clearTimeout(startTimer.current);
    startTimer.current = undefined;
  }

  function clearViewerWait() {
    window.clearTimeout(waitTimer.current);
    waitTimer.current = undefined;
  }

  function clearRequests() {
    clearPendingRequest();
    clearViewerWait();
    activeBatch.current = null;
    window.clearTimeout(cooldownTimer.current);
    cooldownTimer.current = undefined;
    cooldownUntil.current = 0;
  }
  useLayoutEffect(() => clearRequests, []);

  function reset() {
    clearRequests();
    setRequesting(false);
    setCooldownSeconds(0);
    setHasRound(false);
    setEntries([]);
    setRejection(null);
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

  function finishWaitingViewers(status: "timeout" | "disconnected") {
    const batch = activeBatch.current;
    if (!batch?.waitingViewers.size) return;
    batch.waitingViewers.clear();
    clearViewerWait();
    setEntries(current => current.map(entry => entry.status === "waiting" ? { ...entry, status } : entry));
  }

  function handleDisconnected() {
    if (pendingRequestId.current !== null) {
      clearPendingRequest();
      setRequesting(false);
      setRejection("disconnected");
    }
    finishWaitingViewers("disconnected");
  }

  function onCollect() {
    if (!enabled || !connected || pendingRequestId.current !== null || Date.now() < cooldownUntil.current) return;
    const requestId = createOpaqueId();
    if (!requestReports(requestId)) return;
    pendingRequestId.current = requestId;
    setRequesting(true);
    setRejection(null);
    startTimer.current = window.setTimeout(() => {
      clearPendingRequest();
      setRequesting(false);
      setRejection("timeout");
    }, START_WAIT_MS);
  }

  function handleMessage(message: ViewerReportMessage) {
    const { requestId } = message;
    if (message.type === "viewer-report-started" || message.type === "viewer-report-rejected") {
      if (requestId !== pendingRequestId.current) return;
      clearPendingRequest();
      setRequesting(false);
      if (message.type === "viewer-report-rejected") {
        const { reason, retryAfterMs } = message;
        if (reason === "cooldown" && retryAfterMs !== undefined) updateCooldown(Date.now() + retryAfterMs);
        if (reason === "unavailable") setRejection("unavailable");
        debugEvent("viewer-reports", "rejected", { requestId, reason, retryAfterMs });
        return;
      }

      clearViewerWait();
      const waitingViewers = new Set<string>();
      const nextEntries = message.targets.map(({ peerId, displayName, status }): ViewerReportEntry => {
        if (status === "waiting") waitingViewers.add(peerId);
        return { id: peerId, peerId, viewerName: displayName, status };
      });
      activeBatch.current = { requestId, waitingViewers };
      setHasRound(true);
      setRejection(null);
      updateCooldown(Date.now() + COOLDOWN_MS);
      setEntries(nextEntries);
      if (waitingViewers.size > 0) {
        waitTimer.current = window.setTimeout(() => finishWaitingViewers("timeout"), VIEWER_WAIT_MS);
      }
      debugEvent("viewer-reports", "started", { requestId, viewers: message.targets.length });
      return;
    }

    const batch = activeBatch.current;
    if (batch?.requestId !== requestId) return;
    const { peerId } = message;
    batch.waitingViewers.delete(peerId);
    if (batch.waitingViewers.size === 0) clearViewerWait();
    if (message.type === "viewer-report-saved") {
      const { filename, savedAt } = message;
      setEntries(current => current.map(entry => entry.peerId === peerId
        ? { ...entry, status: "saved", filename, savedAt }
        : entry));
      debugEvent("viewer-reports", "saved", { requestId, peerId, filename, savedAt });
    } else {
      const { reason } = message;
      const status = reason === "upload-failed" ? "failed" : reason;
      setEntries(current => current.map(entry => entry.peerId === peerId ? { ...entry, status } : entry));
      debugEvent("viewer-reports", "failed", { requestId, peerId, reason });
    }
  }

  const control: HostViewerReportsControl | undefined = enabled
    ? { connected, requesting, cooldownSeconds, hasRound, entries, rejection, onCollect }
    : undefined;
  return { control, handleMessage, handleDisconnected, reset };
}
