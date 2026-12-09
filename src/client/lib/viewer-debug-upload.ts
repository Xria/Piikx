import { browserDebugEnabled, collectBrowserDebug, debugError, debugEvent } from "./debug";
import { sitePath } from "./site-path";

const UPLOAD_INTERVAL_MS = 5 * 60_000;
const UPLOAD_TIMEOUT_MS = 30_000;
const MAX_REPORT_BYTES = 1024 * 1024;

type ViewerReportUploadFailureReason = "upload-failed" | "timeout";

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
export function startViewerDebugUploads(
  requestTicket: () => boolean,
  initialSequence: number,
  sendFailure?: (requestId: string, reason: ViewerReportUploadFailureReason) => void,
) {
  if (!browserDebugEnabled || typeof CompressionStream === "undefined") return null;
  let afterSequence = initialSequence;
  let waitingForTicket = false;
  let inFlight: AbortController | null = null;
  let pendingManual: { requestId: string; uploadToken: string; resolve: () => void } | null = null;

  const timer = window.setInterval(() => {
    if (!inFlight && !pendingManual) waitingForTicket = requestTicket();
  }, UPLOAD_INTERVAL_MS);

  function cancel(): void {
    waitingForTicket = false;
    pendingManual?.resolve();
    pendingManual = null;
    inFlight?.abort();
  }

  async function runUpload(uploadToken: string, requestId?: string): Promise<void> {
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
      inFlight = null;
      const next = pendingManual;
      pendingManual = null;
      if (next) void runUpload(next.uploadToken, next.requestId).then(next.resolve);
    }
  }

  return {
    cancel,
    dispose() {
      window.clearInterval(timer);
      cancel();
    },
    async upload(uploadToken: string) {
      if (!waitingForTicket) return;
      waitingForTicket = false;
      if (inFlight || pendingManual) return;
      await runUpload(uploadToken);
    },
    uploadManual(requestId: string, uploadToken: string): Promise<void> {
      waitingForTicket = false;
      if (!inFlight) return runUpload(uploadToken, requestId);
      return new Promise<void>(resolve => {
        pendingManual?.resolve();
        pendingManual = { requestId, uploadToken, resolve };
      });
    },
  };
}
