import { afterEach, describe, expect, it, vi } from "vitest";

import { parseAppRoute } from "../src/client/lib/session";
import { authenticate, loadMonitor, MonitorError, type Health, type Series } from "../src/client/pages/monitor/api";
import { span, stamp } from "../src/client/pages/monitor/format";
import { availabilitySamples, gapMinutes, healthCharts, historyThrough, linkRates } from "../src/client/pages/monitor/health";
import { niceCeil } from "../src/client/pages/monitor/plot";
import { parseRemainingMinutes, shareCharts } from "../src/client/pages/monitor/sharing";
import { overallStatus } from "../src/client/pages/monitor/status";

const HOUR = 3_600_000;
const T0 = Date.UTC(2026, 11, 12, 0); // 08:00 UTC+8

function probe(overrides: Partial<Health["probes"]["host"]> = {}): Health["probes"]["host"] {
  return { enabled: true, stale: false, lastLiveAt: T0, acceptedThrough: T0, checks: [], availability: 1, ...overrides };
}

function health(overrides: Partial<Health> = {}): Health {
  return {
    startMs: T0 - 24 * HOUR, endMs: T0,
    probes: { external: probe(), host: probe() },
    link: [], hourly: [], gaps: [], incidents: [], ...overrides,
  };
}

const quiet = { eventsDropped: 0, lastWriteMs: T0, targets: [] };

function bucket(startMs: number, watchSuccess: number, watchFail: number): Series["buckets"][number] {
  return {
    startMs, shareStarts: 0, hostFailures: 0, watchSuccess, watchFail, interrupted: 0, recovered: 0, lost: 0,
    routes: { direct: 0, relay: 0, sfu: 0, agora: 0 }, firstFrame: { p50Ms: 900, p90Ms: 2000 },
  };
}

afterEach(() => vi.unstubAllGlobals());

describe("monitor page", () => {
  it("accepts whole console minutes including grouped digits without treating an empty field as exhaustion", () => {
    expect(parseRemainingMinutes(" 8,123 ", 10000)).toBe(8123);
    expect(parseRemainingMinutes("10000", 10000)).toBe(10000);
    expect(parseRemainingMinutes("0", 10000)).toBe(0);
    for (const value of ["", " ", "-2", "1.2", "1,2", "5e3", "10,001"]) {
      expect(parseRemainingMinutes(value, 10000)).toBeNull();
    }
  });

  it("has its own route", () => {
    expect(parseAppRoute("/monitor")).toEqual({ kind: "monitor" });
    expect(parseAppRoute("/monitor/")).toEqual({ kind: "monitor" });
    expect(parseAppRoute("/monitor/x")).toEqual({ kind: "unknown" });
  });

  it("separates counts from the success rate and hides thin quantiles", () => {
    const [counts, rate, , frame] = shareCharts({ bucketHours: 1, buckets: [bucket(T0, 0, 0), bucket(T0 + HOUR, 4, 1)] });
    expect(counts!.unit).toBe("count");
    expect(rate!.unit).toBe("percent");
    expect(rate!.rows.map(row => row.values[0])).toEqual([null, 80]);
    expect(rate!.rows[1]!.samples).toBe(5);
    expect(frame!.rows.every(row => row.values.every(value => value === null))).toBe(true);
  });

  it("distinguishes a poor link from an outage and counts retries by check", () => {
    const row = { check: "stun_3478", samples: 10, firstFailed: 4, retried: 4, recovered: 3, retries: 9 } as const;
    expect(linkRates(row)).toEqual({ firstFailure: 0.4, retrySuccess: 0.75 });
    expect(linkRates({ ...row, retried: 0, recovered: 0 })).toMatchObject({ retrySuccess: null });
    const external = probe({ checks: [{ name: "link", status: "warn", waiting: false }] });
    const data = health({ probes: { external, host: probe() } });
    expect(overallStatus(data, quiet)).toEqual({ state: "warn", causes: ["monitor.check.link"] });
    data.incidents.push({ id: 1, probe: "external", check: "stun_3478", level: "fail",
      reason: "no_response", startMs: T0, endMs: null });
    expect(overallStatus(data, quiet)).toEqual({ state: "fail", causes: ["monitor.check.stun_3478"] });
  });

  it("buckets health rows like the share series", () => {
    const row = (hourMs: number, check: Health["hourly"][number]["check"], extra: Partial<Health["hourly"][number]>) => ({
      hourMs, probe: check === "https" ? "external" as const : "host" as const, check,
      ok: 1, warn: 0, fail: 0, avgDurationMs: null, valueMin: null, valueMax: null, ...extra,
    });
    const data = health({
      hourly: [
        row(T0, "https", { ok: 3, avgDurationMs: 100 }),
        row(T0 + HOUR, "https", { ok: 1, avgDurationMs: 500 }),
        row(T0, "disk", { valueMax: 20 }),
        row(T0 + HOUR, "disk", { valueMax: 30 }),
        row(T0, "memory", { valueMin: 60 }),
        row(T0 + HOUR, "memory", { valueMin: 40 }),
        row(T0 + 6 * HOUR, "disk", { valueMax: 99 }),
      ],
      gaps: [{ probe: "host", startMs: T0 + 2 * HOUR, endMs: T0 + 2 * HOUR + 60_000 }],
    });
    const [latency, , resources] = healthCharts(data, [T0, T0 + 6 * HOUR], 6);
    expect(latency!.labels).toEqual(["monitor.check.https", "monitor.check.server", "monitor.check.apache"]);
    expect(latency!.rows[0]!.values).toEqual([200, null, null]);
    expect(resources!.rows[0]!.values).toEqual([30, 40]);
    expect(resources!.rows[0]!.gaps).toEqual(["host"]);
    expect(resources!.rows[1]!.values).toEqual([99, null]);
    expect(resources!.rows[1]!.gaps).toBeUndefined();
  });

  it("drops the lines of disabled probes", () => {
    const charts = healthCharts(health({ probes: { external: probe({ enabled: false }), host: probe() } }), [T0], 1);
    expect(charts[0]!.labels).toEqual(["monitor.check.server", "monitor.check.apache"]);
    expect(healthCharts(health({ probes: { external: probe({ enabled: false }), host: probe({ enabled: false }) } }), [T0], 1))
      .toEqual([]);
  });

  it("warns on a single failed sample and follows open incidents until they close", () => {
    const disk = { name: "disk", waiting: false, status: "fail" } as const;
    const incident = { id: 1, probe: "host", check: "disk", level: "fail", reason: "full", startMs: T0, endMs: null } as const;
    const probes = { external: probe(), host: probe({ checks: [disk] }) };
    const warning = { state: "warn", causes: ["monitor.check.disk"] };
    expect(overallStatus(health({ probes }), quiet)).toEqual(warning);
    expect(overallStatus(health({ incidents: [{ ...incident, level: "warn" }] }), quiet)).toEqual(warning);
    expect(overallStatus(health({ probes, incidents: [{ ...incident, level: "warn" }] }), quiet)).toEqual(warning);
    probes.host = probe({ checks: [{ ...disk, status: "ok" }] });
    expect(overallStatus(health({ probes, incidents: [incident] }), quiet))
      .toEqual({ state: "fail", causes: ["monitor.check.disk"] });
    expect(overallStatus(health({ probes, incidents: [{ ...incident, endMs: T0 + 60_000 }] }), quiet))
      .toEqual({ state: "ok", causes: [] });
  });

  it("lists only faults, with stale probes first, and ignores disabled probes", () => {
    const external = probe({ stale: true, checks: [{ name: "https", waiting: true }] });
    const probes = { external, host: probe() };
    expect(overallStatus(health({ probes }), quiet)).toEqual({ state: "fail", causes: [{ stale: "external" }] });
    const incident = { id: 1, probe: "external", check: "stun_public", level: "fail", reason: "timeout", startMs: T0, endMs: null } as const;
    expect(overallStatus(health({ probes: { ...probes, external: { ...external, enabled: false } }, incidents: [incident] }), quiet))
      .toEqual({ state: "ok", causes: [] });
    const data = health({
      probes: { external, host: probe({ stale: true }) },
      incidents: [{ ...incident, id: 2, probe: "host", check: "server" }, incident],
    });
    expect(overallStatus(data, { ...quiet, eventsDropped: 1 })).toEqual({
      state: "fail", causes: [{ stale: "external" }, { stale: "host" }, "monitor.check.stun_public", "monitor.check.server"],
    });
  });

  it("lists check warnings in dashboard order before self-check warnings", () => {
    const external = probe({ checks: [{ name: "stun_public", waiting: false, status: "fail" }] });
    const host = probe({ checks: [{ name: "disk", waiting: true }, { name: "server", waiting: false, status: "warn" }] });
    const dropped = { ...quiet, eventsDropped: 2 };
    expect(overallStatus(health(), dropped)).toEqual({ state: "warn", causes: ["monitor.dropped"] });
    const target = { target: "test", lastDelivery: { target: "test", status: "failed", timestampMs: T0, latencyMs: 10 } } as const;
    expect(overallStatus(health({ probes: { external, host } }), { ...dropped, targets: [target] })).toEqual({
      state: "warn",
      causes: ["monitor.check.stun_public", "monitor.check.server", "monitor.check.disk", "monitor.dropped", "monitor.failed"],
    });
  });

  it("reports backfill progress, gaps and availability samples", () => {
    expect(historyThrough(probe({ acceptedThrough: T0 - 60_000 }), T0)).toBeNull();
    expect(historyThrough(probe({ acceptedThrough: T0 - 10 * 60_000 }), T0)).toBe(T0 - 9 * 60_000);
    expect(gapMinutes({ gaps: [{ probe: "host", startMs: T0 - 30 * 60_000, endMs: T0 + HOUR }] }, T0 - HOUR, T0)).toBe(30);
    expect(availabilitySamples([
      { hourMs: T0, probe: "host", check: "server", ok: 50, warn: 5, fail: 5, avgDurationMs: 10, valueMin: null, valueMax: null },
      { hourMs: T0, probe: "host", check: "apache", ok: 60, warn: 0, fail: 0, avgDurationMs: 10, valueMin: null, valueMax: null },
    ], "host")).toBe(60);
  });

  it("rounds axis ends to readable values", () => {
    expect([495, 11, 7, 100, 8000, 1, 0.07, 0].map(niceCeil)).toEqual([500, 12, 8, 100, 8000, 1, 0.08, 0]);
  });

  it("formats times in UTC+8 and durations in two units", () => {
    const t = (key: string, values: Record<string, string> = {}) => key + JSON.stringify(values);
    expect(stamp(T0)).toBe("12-12 08:00:00");
    expect(stamp(T0, "clock")).toBe("08:00");
    expect(span(90 * 60_000, t as never)).toBe('monitor.spanHours{"h":"1","m":"30"}');
    expect(span(26 * HOUR, t as never)).toBe('monitor.spanDays{"d":"1","h":"2"}');
    expect(span(30_000, t as never)).toBe("monitor.spanUnderMinute{}");
  });

  it("maps monitor API responses to access states", async () => {
    const respond = (status: number, headers: Record<string, string> = {}) =>
      vi.fn(async () => new Response(status === 200 ? '{"authenticated":true}' : "{}", { status, headers }));
    const signal = new AbortController().signal;
    const failure = (promise: Promise<unknown>) => promise.then(() => null, (error: MonitorError) => [error.kind, error.seconds]);

    vi.stubGlobal("fetch", respond(401));
    expect(await failure(authenticate("secret", signal))).toEqual(["wrong", 0]);
    expect(await failure(loadMonitor("24h", signal))).toEqual(["login", 0]);
    vi.stubGlobal("fetch", respond(404));
    expect(await failure(loadMonitor("24h", signal))).toEqual(["disabled", 0]);
    vi.stubGlobal("fetch", respond(429, { "Retry-After": "42" }));
    expect(await failure(authenticate("secret", signal))).toEqual(["wait", 42]);
    vi.stubGlobal("fetch", respond(200));
    await expect(authenticate(null, signal)).resolves.toEqual({ authenticated: true });
  });
});
