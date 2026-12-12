import { z } from "zod";
import { sitePath } from "../../lib/site-path";

export const ranges = ["24h", "7d", "30d"] as const;
export type Range = typeof ranges[number];

const number = z.number();
const measurement = number.nullable();
const delivery = z.object({
  target: z.string(), timestampMs: number, status: z.enum(["ok", "failed"]), latencyMs: number,
});
export type Delivery = z.infer<typeof delivery>;

const counts = z.object({
  shareStarts: number, hostFailures: number, watchSuccess: number, watchFail: number, interrupted: number, recovered: number, lost: number,
  routes: z.object({ direct: number, relay: number, sfu: number, agora: number }),
  firstFrame: z.object({
    p50Ms: measurement, p90Ms: measurement, p50AboveMax: z.boolean().optional(), p90AboveMax: z.boolean().optional(),
  }),
});
const agoraUsage = z.object({
  month: z.string(), usedSeconds: number, budgetSeconds: number, exhausted: z.boolean(), unavailable: z.boolean(),
});
export type AgoraUsage = z.infer<typeof agoraUsage>;
const overview = counts.extend({
  endMs: number, successRate: measurement, successSamples: number, directShare: measurement,
  online: z.object({ shares: number, viewers: number }),
  agora: agoraUsage.optional(),
  selfCheck: z.object({
    eventsDropped: number, lastWriteMs: measurement,
    targets: z.array(z.object({ target: z.string(), lastDelivery: delivery.nullable() })),
  }),
});
const series = z.object({
  bucketHours: number, buckets: z.array(counts.extend({ startMs: number })),
});
const failures = z.object({
  reasons: z.array(z.object({ reason: z.string(), count: number })),
  recent: z.array(z.object({
    timestampMs: number, eventType: z.enum(["host_share_failed", "viewer_watch_failed", "viewer_watch_lost"]),
    room: z.string(), viewerSeq: number, routePolicy: z.string(), attemptedRoutes: z.array(z.string()),
    reason: z.string(), reportFilename: z.string().optional(), nearbyReportFilename: z.string().optional(),
  })),
});

export const probeNames = ["external", "host"] as const;
const probe = z.enum(probeNames);
const check = z.enum([
  "container", "server", "apache", "stun_local", "stun_third_party", "cert_file",
  "cert_renewal", "disk", "memory", "https", "cert_external", "stun_public",
  "stun_3478", "stun_3479", "stun_3480", "link",
]);
const latest = z.object({
  name: check, waiting: z.boolean(), status: z.enum(["ok", "warn", "fail"]).optional(),
  statusSince: measurement.optional(), collectedAt: measurement.optional(),
  durationMs: number.optional(), value: number.optional(), reason: z.string().optional(),
});
const health = z.object({
  startMs: number, endMs: number,
  probes: z.record(probe, z.object({
    enabled: z.boolean(), stale: z.boolean(), lastLiveAt: measurement, acceptedThrough: measurement,
    image: z.string().optional(), checks: z.array(latest), availability: measurement,
  })),
  link: z.array(z.object({
    check: z.enum(["https", "stun_3478", "stun_3479", "stun_3480", "report"]),
    samples: number, firstFailed: number, retried: number, recovered: number, retries: number,
  })),
  hourly: z.array(z.object({
    hourMs: number, probe, check, ok: number, warn: number, fail: number,
    avgDurationMs: measurement, valueMin: measurement, valueMax: measurement,
  })),
  gaps: z.array(z.object({ probe, startMs: number, endMs: number })),
  incidents: z.array(z.object({
    id: number, probe, check, level: z.enum(["warn", "fail"]), reason: z.string(), startMs: number, endMs: measurement,
  })),
});
export type Health = z.infer<typeof health>;
export type Probe = z.infer<typeof probe>;
export type LatestCheck = z.infer<typeof latest>;
export type Series = z.infer<typeof series>;
export type Snapshot = Awaited<ReturnType<typeof loadMonitor>>;

export class MonitorError extends Error {
  constructor(readonly kind: "login" | "wrong" | "wait" | "disabled" | "unavailable", readonly seconds = 0) {
    super(kind);
  }
}

async function request<T>(path: string, schema: z.ZodType<T>, init: RequestInit): Promise<T> {
  const response = await fetch(sitePath(`/api/monitor/${path}`), { cache: "no-store", ...init });
  if (response.status === 404) throw new MonitorError("disabled");
  if (response.status === 401) throw new MonitorError(path === "auth" && init.method === "POST" ? "wrong" : "login");
  if (response.status === 429) throw new MonitorError("wait", Number(response.headers.get("Retry-After")));
  if (!response.ok) throw new MonitorError("unavailable");
  return schema.parse(await response.json());
}

export function authenticate(password: string | null, signal: AbortSignal) {
  return request("auth", z.object({ authenticated: z.boolean() }), password === null
    ? { method: "DELETE", signal }
    : { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ password }), signal });
}

export function testAlert(signal: AbortSignal) {
  return request("test-alert", z.object({ results: z.array(delivery) }), { method: "POST", signal });
}

export function correctQuota(month: string, remainingMinutes: number, signal: AbortSignal) {
  return request("agora-quota", agoraUsage, {
    method: "POST", headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ month, remainingMinutes }), signal,
  });
}

export async function loadMonitor(range: Range, signal: AbortSignal) {
  const query = `?range=${range}`;
  // Only request the rest of the dashboard after the cookie has been accepted.
  const summary = await request("overview" + query, overview, { signal });
  const [traffic, issues, site] = await Promise.all([
    request("series" + query, series, { signal }),
    request("failures" + query + "&limit=50", failures, { signal }),
    request("health/overview" + query, health, { signal }),
  ]);
  return { overview: summary, series: traffic, failures: issues, health: site };
}
