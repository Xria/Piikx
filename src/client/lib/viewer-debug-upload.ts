import { browserDebugEnabled, collectBrowserDebug, debugError, debugEvent } from "./debug";

const UPLOAD_INTERVAL_MS = 5 * 60_000;
const UPLOAD_TIMEOUT_MS = 30_000;
const MAX_REPORT_BYTES = 1024 * 1024;

async function packReport(afterSequence: number, signal: AbortSignal) {
  const report = await collectBrowserDebug(afterSequence);
  const lastSequence = report.history.lastSequence;
  if (lastSequence === null) return null;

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
export function startViewerDebugUploads(requestTicket: () => boolean, initialSequence: number) {
  if (!browserDebugEnabled || typeof CompressionStream === "undefined") return null;
  let afterSequence = initialSequence;
  let waitingForTicket = false;
  let inFlight: AbortController | null = null;

  const timer = window.setInterval(() => {
    if (!inFlight) waitingForTicket = requestTicket();
  }, UPLOAD_INTERVAL_MS);

  function cancel(): void {
    waitingForTicket = false;
    inFlight?.abort();
  }

  return {
    cancel,
    dispose() {
      window.clearInterval(timer);
      cancel();
    },
    async upload(uploadToken: string) {
      if (!waitingForTicket || inFlight) return;
      waitingForTicket = false;
      const controller = inFlight = new AbortController();
      const { signal } = controller;
      const deadline = window.setTimeout(() => controller.abort(), UPLOAD_TIMEOUT_MS);
      try {
        const data = await packReport(afterSequence, signal);
        if (!data || signal.aborted) return;
        const response = await fetch("/api/viewer-debug-report", {
          method: "POST",
          headers: { "Content-Type": "application/gzip", Authorization: `Bearer ${uploadToken}` },
          body: data.gzip,
          redirect: "error",
          signal,
        });
        if (response.status !== 204) {
          debugEvent("debug-upload", "rejected", { status: response.status });
          return;
        }
        if (signal.aborted) return;
        afterSequence = data.lastSequence;
        debugEvent("debug-upload", "saved", { bytes: data.gzip.size });
      } catch (error) {
        if (!signal.aborted) debugError("debug-upload", "failed", error);
      } finally {
        window.clearTimeout(deadline);
        inFlight = null;
      }
    },
  };
}
