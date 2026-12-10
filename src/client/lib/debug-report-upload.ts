import type { DebugReportUploadMessage } from "../../shared/protocol";
import { browserDebugEnabled, browserDiagnosticsLevel, collectBrowserDebug, debugError, debugEvent } from "./debug";
import { sitePath } from "./site-path";

const AUTO_INTERVAL_MS = 5 * 60_000;
const UPLOAD_TIMEOUT_MS = 30_000;
const MANUAL_TOKEN_TIMEOUT_MS = 10_000;
const MANUAL_COOLDOWN_MS = 60_000;
const COOLDOWN_TICK_MS = 1_000;
const MAX_REPORT_BYTES = 1024 * 1024;

export type DebugReportRole = DebugReportUploadMessage["role"];
export type DebugReportUploadFailureReason = "upload-failed" | "timeout";
export type DebugReportManualFailure = "unavailable" | "timeout" | "upload-failed" | "cooldown";

/** Receipt for a self-initiated manual upload; the Server chooses the filename. */
export interface DebugReportReceipt {
  role: DebugReportRole;
  filename: string;
  savedAt: string;
}

export interface DebugReportUploadOptions {
  role: DebugReportRole;
  initialSequence: number;
  /** Debug only: requests one periodic automatic credential; ignored in support. */
  requestAutoTicket?: () => boolean;
  /** Requests one self-initiated manual credential; used by Debug and support. */
  requestManualTicket?: () => boolean;
  /** Legacy host-requested Viewer flow only: notifies the Host through the round. */
  sendFailure?: (requestId: string, reason: DebugReportUploadFailureReason) => void;
}

/** The role-agnostic control a page passes to the shared manual upload button. */
export interface DebugReportUploadControl {
  requestManual(onUploading?: () => void): Promise<DebugReportReceipt>;
  manualCooldownSeconds(): number;
  subscribe(listener: () => void): () => void;
}

export interface DebugReportUpload extends DebugReportUploadControl {
  /** Routes one `debug-report-upload` credential from the page message handler. */
  accept(ticket: DebugReportUploadMessage): Promise<void>;
  /** Legacy automatic credential from `viewer-report-upload`. */
  upload(uploadToken: string): Promise<void>;
  /** Legacy host-requested credential from `viewer-report-request`. */
  uploadManual(requestId: string, uploadToken: string): Promise<void>;
  cancel(): void;
  dispose(): void;
}

/** Distinguishable manual-upload rejection so the UI can explain the state. */
export class DebugReportManualError extends Error {
  constructor(readonly reason: DebugReportManualFailure) {
    super(reason);
    this.name = "DebugReportManualError";
  }
}

async function packReport(afterSequence: number, signal: AbortSignal, allowEmpty: boolean) {
  const report = await collectBrowserDebug(afterSequence);
  const lastSequence = report.history.lastSequence;
  if (!allowEmpty && lastSequence === null) return null;

  while (!signal.aborted) {
    const json = new Blob([JSON.stringify(report)]);
    const gzip = await new Response(json.stream().pipeThrough(new CompressionStream("gzip"))).blob();
    if (gzip.size <= MAX_REPORT_BYTES) return { gzip, lastSequence };
    if (report.events.length <= 1) return null;

    // Keep recent events if the compressed report still exceeds the request limit.
    const removed = report.events.splice(0, Math.floor(report.events.length / 2));
    const encoder = new TextEncoder();
    const first = report.events[0]!;
    report.partial = true;
    report.history.retainedEvents = report.events.length;
    report.history.retainedBytes -= removed.reduce((bytes, event) =>
      bytes + encoder.encode(JSON.stringify(event)).byteLength, 0);
    report.history.firstSequence = first.sequence;
    report.history.firstAt = first.at;
  }
  return null;
}

// The room socket supplies authority. The larger report travels separately so
// media negotiation retains the existing signaling message limit and queue.
export function startDebugReportUploads(options: DebugReportUploadOptions): DebugReportUpload | null {
  if (browserDiagnosticsLevel === "off" || typeof CompressionStream === "undefined") return null;
  const { role, requestAutoTicket, requestManualTicket, sendFailure } = options;
  let afterSequence = options.initialSequence;
  let waitingForTicket = false;
  let disposed = false;
  // Legacy flows keep one serialized slot so an automatic upload and a
  // host-requested manual upload never race.
  let inFlight: AbortController | null = null;
  let pendingLegacyManual: { requestId: string; uploadToken: string; resolve: () => void } | null = null;
  const manualControllers = new Set<AbortController>();
  let pendingManualRequest: {
    promise: Promise<DebugReportReceipt>;
    resolve: (receipt: DebugReportReceipt) => void;
    reject: (error: DebugReportManualError) => void;
    timer: number;
    onUploading?: () => void;
  } | null = null;
  let manualCooldownUntil = 0;
  let cooldownTimer: number | undefined;
  const listeners = new Set<() => void>();

  // Periodic uploads belong to the explicit debug opt-in; a support session
  // uploads only when its user asks.
  const timer = browserDebugEnabled && requestAutoTicket ? window.setInterval(() => {
    if (!inFlight && !pendingLegacyManual && !pendingManualRequest) {
      waitingForTicket = requestAutoTicket();
    }
  }, AUTO_INTERVAL_MS) : undefined;

  function notify(): void {
    for (const listener of [...listeners]) {
      try {
        listener();
      } catch {
        // A UI subscriber cannot break upload bookkeeping.
      }
    }
  }

  function manualCooldownSeconds(): number {
    return Math.max(0, Math.ceil((manualCooldownUntil - Date.now()) / 1_000));
  }

  function startManualCooldown(): void {
    manualCooldownUntil = Date.now() + MANUAL_COOLDOWN_MS;
    notify();
    if (cooldownTimer !== undefined) return;
    const tick = () => {
      if (disposed) return;
      if (manualCooldownSeconds() <= 0) {
        window.clearInterval(cooldownTimer);
        cooldownTimer = undefined;
      }
      notify();
    };
    cooldownTimer = window.setInterval(tick, COOLDOWN_TICK_MS);
  }

  function cancelPendingManual(reason: DebugReportManualFailure): void {
    const pending = pendingManualRequest;
    pendingManualRequest = null;
    if (!pending) return;
    window.clearTimeout(pending.timer);
    pending.reject(new DebugReportManualError(reason));
  }

  function cancel(): void {
    waitingForTicket = false;
    pendingLegacyManual?.resolve();
    pendingLegacyManual = null;
    inFlight?.abort();
    for (const controller of manualControllers) controller.abort();
    manualControllers.clear();
    cancelPendingManual("unavailable");
  }

  async function readManualReceipt(response: Response): Promise<DebugReportReceipt> {
    const savedAt = new Date().toISOString();
    if (response.status !== 200) return { role, filename: "", savedAt };
    try {
      const body = await response.json() as Record<string, unknown>;
      if ((body.role === "host" || body.role === "viewer") &&
        typeof body.filename === "string" && body.filename !== "" &&
        typeof body.savedAt === "string" && body.savedAt !== "") {
        return { role: body.role, filename: body.filename, savedAt: body.savedAt };
      }
    } catch {
      // A 2xx response without a JSON receipt still proves the Server saved it.
    }
    return { role, filename: "", savedAt };
  }

  async function runManualUpload(uploadToken: string): Promise<DebugReportReceipt> {
    const controller = new AbortController();
    const { signal } = controller;
    manualControllers.add(controller);
    let timedOut = false;
    const deadline = window.setTimeout(() => {
      if (signal.aborted) return;
      timedOut = true;
      controller.abort();
    }, UPLOAD_TIMEOUT_MS);
    try {
      // A self-initiated manual report retains the whole history, like export,
      // so the saved file is self-contained. The automatic delta cursor is not
      // moved: automatic uploads stay deltas since the last successful auto.
      const data = await packReport(0, signal, true);
      if (signal.aborted) throw new DebugReportManualError(timedOut ? "timeout" : "unavailable");
      if (!data) throw new DebugReportManualError("upload-failed");
      const response = await fetch(sitePath("/api/debug-report"), {
        method: "POST",
        headers: { "Content-Type": "application/gzip", Authorization: `Bearer ${uploadToken}` },
        body: data.gzip,
        redirect: "error",
        signal,
      });
      if (signal.aborted) throw new DebugReportManualError(timedOut ? "timeout" : "unavailable");
      if (!response.ok) {
        debugEvent("debug-upload", "rejected", { role, manual: true, status: response.status });
        throw new DebugReportManualError("upload-failed");
      }
      const receipt = await readManualReceipt(response);
      debugEvent("debug-upload", "saved", {
        role, manual: true, bytes: data.gzip.size, filename: receipt.filename,
      });
      return receipt;
    } catch (error) {
      if (error instanceof DebugReportManualError) throw error;
      if (signal.aborted) throw new DebugReportManualError(timedOut ? "timeout" : "unavailable");
      debugError("debug-upload", "failed", error, { role, manual: true });
      throw new DebugReportManualError("upload-failed");
    } finally {
      window.clearTimeout(deadline);
      manualControllers.delete(controller);
    }
  }

  async function requestManual(onUploading?: () => void): Promise<DebugReportReceipt> {
    if (disposed) throw new DebugReportManualError("unavailable");
    if (pendingManualRequest) {
      pendingManualRequest.onUploading ??= onUploading;
      return pendingManualRequest.promise;
    }
    if (Date.now() < manualCooldownUntil) throw new DebugReportManualError("cooldown");
    if (!requestManualTicket) throw new DebugReportManualError("unavailable");

    let resolve!: (receipt: DebugReportReceipt) => void;
    let reject!: (error: DebugReportManualError) => void;
    const promise = new Promise<DebugReportReceipt>((onResolve, onReject) => {
      resolve = onResolve;
      reject = onReject;
    });
    // The Server stays silent when its cooldown denies the credential, so the
    // UI gets a bounded wait instead of a stuck request.
    const pending = {
      promise, resolve, reject, onUploading,
      timer: window.setTimeout(() => {
        if (pendingManualRequest !== pending) return;
        pendingManualRequest = null;
        reject(new DebugReportManualError("timeout"));
        debugEvent("debug-upload", "manual-token-timeout", { role });
      }, MANUAL_TOKEN_TIMEOUT_MS),
    };
    pendingManualRequest = pending;
    if (!requestManualTicket()) {
      pendingManualRequest = null;
      window.clearTimeout(pending.timer);
      throw new DebugReportManualError("unavailable");
    }
    // Manual credentials have a Server-side 60s cooldown; mirror it locally so
    // the UI can explain the wait and the page does not ask into a refusal.
    startManualCooldown();
    debugEvent("debug-upload", "manual-token-requested", { role });
    return promise;
  }

  function acceptManual(ticket: DebugReportUploadMessage): void {
    const pending = pendingManualRequest;
    if (!pending) {
      debugEvent("debug-upload", "manual-token-unexpected", { role });
      return;
    }
    pendingManualRequest = null;
    window.clearTimeout(pending.timer);
    pending.onUploading?.();
    void runManualUpload(ticket.uploadToken).then(pending.resolve, pending.reject);
  }

  // Automatic uploads keep sending deltas since the last successful auto upload.
  async function uploadAutomatic(uploadToken: string): Promise<void> {
    const controller = inFlight = new AbortController();
    const { signal } = controller;
    const deadline = window.setTimeout(() => {
      if (!signal.aborted) controller.abort();
    }, UPLOAD_TIMEOUT_MS);
    try {
      const data = await packReport(afterSequence, signal, false);
      if (signal.aborted || !data) return;
      const response = await fetch(sitePath("/api/debug-report"), {
        method: "POST",
        headers: { "Content-Type": "application/gzip", Authorization: `Bearer ${uploadToken}` },
        body: data.gzip,
        redirect: "error",
        signal,
      });
      if (signal.aborted) return;
      if (!response.ok) {
        debugEvent("debug-upload", "rejected", { role, status: response.status });
        return;
      }
      afterSequence = data.lastSequence ?? afterSequence;
      debugEvent("debug-upload", "saved", { role, bytes: data.gzip.size });
    } catch (error) {
      if (!signal.aborted) debugError("debug-upload", "failed", error, { role });
    } finally {
      window.clearTimeout(deadline);
      if (inFlight === controller) inFlight = null;
      const next = pendingLegacyManual;
      pendingLegacyManual = null;
      if (next) void runLegacyUpload(next.uploadToken, next.requestId).then(next.resolve);
    }
  }

  // Legacy Viewer automatic and host-requested manual uploads stay on the
  // legacy endpoint with the original 204 acknowledgement and delta cursor.
  async function runLegacyUpload(uploadToken: string, requestId?: string): Promise<void> {
    const controller = inFlight = new AbortController();
    const { signal } = controller;
    let timedOut = false;
    let failed = false;
    const deadline = window.setTimeout(() => {
      if (signal.aborted) return;
      timedOut = true;
      controller.abort();
    }, UPLOAD_TIMEOUT_MS);
    try {
      const data = await packReport(afterSequence, signal, requestId !== undefined);
      if (signal.aborted) return;
      if (!data) {
        if (requestId !== undefined) {
          debugEvent("debug-upload", "pack-failed", { manual: true, requestId });
          failed = true;
        }
        return;
      }
      const response = await fetch(sitePath("/api/viewer-debug-report"), {
        method: "POST",
        headers: { "Content-Type": "application/gzip", Authorization: `Bearer ${uploadToken}` },
        body: data.gzip,
        redirect: "error",
        signal,
      });
      if (signal.aborted) return;
      if (response.status !== 204) {
        debugEvent("debug-upload", "rejected", { status: response.status });
        failed = true;
        return;
      }
      afterSequence = data.lastSequence ?? afterSequence;
      debugEvent("debug-upload", "saved", requestId === undefined
        ? { bytes: data.gzip.size }
        : { bytes: data.gzip.size, manual: true, requestId });
    } catch (error) {
      if (!signal.aborted) {
        debugError("debug-upload", "failed", error);
        failed = true;
      }
    } finally {
      window.clearTimeout(deadline);
      if (requestId !== undefined) {
        if (timedOut) debugEvent("debug-upload", "timed-out", { manual: true, requestId });
        if (timedOut || (failed && !signal.aborted)) {
          try {
            sendFailure?.(requestId, timedOut ? "timeout" : "upload-failed");
          } catch (error) {
            debugError("debug-upload", "failure-notice-failed", error, { requestId });
          }
        }
      }
      if (inFlight === controller) inFlight = null;
      const next = pendingLegacyManual;
      pendingLegacyManual = null;
      if (next) void runLegacyUpload(next.uploadToken, next.requestId).then(next.resolve);
    }
  }

  return {
    async accept(ticket) {
      if (disposed || ticket.role !== role) return;
      if (ticket.manual) {
        acceptManual(ticket);
        return;
      }
      // Automatic credentials are only used for a request this page made.
      if (!waitingForTicket) return;
      waitingForTicket = false;
      if (inFlight || pendingLegacyManual || pendingManualRequest) return;
      await uploadAutomatic(ticket.uploadToken);
    },
    async upload(uploadToken) {
      if (!waitingForTicket) return;
      waitingForTicket = false;
      if (inFlight || pendingLegacyManual) return;
      await runLegacyUpload(uploadToken);
    },
    uploadManual(requestId, uploadToken) {
      waitingForTicket = false;
      if (!inFlight) return runLegacyUpload(uploadToken, requestId);
      return new Promise<void>(resolve => {
        pendingLegacyManual?.resolve();
        pendingLegacyManual = { requestId, uploadToken, resolve };
      });
    },
    requestManual,
    manualCooldownSeconds,
    subscribe(listener) {
      if (disposed) return () => undefined;
      listeners.add(listener);
      return () => { listeners.delete(listener); };
    },
    cancel,
    dispose() {
      if (disposed) return;
      disposed = true;
      if (timer !== undefined) window.clearInterval(timer);
      if (cooldownTimer !== undefined) window.clearInterval(cooldownTimer);
      cooldownTimer = undefined;
      cancel();
      listeners.clear();
    },
  };
}

/**
 * @deprecated Legacy Viewer-only entry point. Kept so the pre-classification
 * host-requested Viewer flow stays on the same code path while its tests and
 * older pages exist.
 */
export function startViewerDebugUploads(
  requestTicket: () => boolean,
  initialSequence: number,
  sendFailure?: (requestId: string, reason: DebugReportUploadFailureReason) => void,
): DebugReportUpload | null {
  return startDebugReportUploads({
    role: "viewer",
    initialSequence,
    requestAutoTicket: requestTicket,
    sendFailure,
  });
}
