import type { CopyKey } from "../../ui/copy";
import { probeNames, type Health, type LatestCheck, type Probe } from "./api";
import type { ChartData } from "./plot";
import type { Unit } from "./format";

type Check = LatestCheck["name"];
type Row = Health["hourly"][number];

const MINUTE = 60_000;
const HOUR = 60 * MINUTE;

// Fixed by the Server's allowlist and shown in this order.
export const probeChecks: Record<Probe, readonly Check[]> = {
  external: ["https", "cert_external", "stun_public", "stun_3478", "stun_3479", "stun_3480", "link"],
  host: ["container", "server", "apache", "stun_local", "stun_third_party", "cert_file", "cert_renewal", "disk", "memory"],
};

// The probe gives each check's value one meaning (ADR-P0007 section 2).
export const checkValueKinds: Partial<Record<Check, "restarts" | "days" | "used" | "available" | "endpoints">> = {
  container: "restarts",
  cert_file: "days",
  cert_external: "days",
  disk: "used",
  memory: "available",
  stun_local: "endpoints",
  stun_third_party: "endpoints",
  stun_public: "endpoints",
};

// Availability is measured on the check that answers "can the site be used".
export const availabilityCheck: Record<Probe, Check> = { external: "https", host: "server" };

export function enabledProbes(health: Pick<Health, "probes">): Probe[] {
  return probeNames.filter(name => health.probes[name].enabled);
}

export function linkRates(row: Health["link"][number]) {
  return {
    firstFailure: row.samples ? row.firstFailed / row.samples : null,
    retrySuccess: row.retried ? row.recovered / row.retried : null,
  };
}

export function availabilitySamples(hourly: Row[], probe: Probe): number {
  return hourly.reduce((sum, row) => row.probe === probe && row.check === availabilityCheck[probe]
    ? sum + row.ok + row.warn + row.fail : sum, 0);
}

// History lags while a probe backfills after an outage. Returns the end of committed history.
export function historyThrough(probe: Health["probes"][Probe], endMs: number): number | null {
  if (probe.acceptedThrough === null) return null;
  const through = probe.acceptedThrough + MINUTE;
  return endMs - through > 2 * MINUTE ? through : null;
}

type Aggregate = "average" | "min" | "max";
interface Line { label: CopyKey; probe: Probe; check: Check; pick: Aggregate }

function bucketValue(rows: Row[], { probe, check, pick }: Line, startMs: number, endMs: number): number | null {
  let weighted = 0;
  let weight = 0;
  let value: number | null = null;
  for (const row of rows) {
    if (row.probe !== probe || row.check !== check || row.hourMs < startMs || row.hourMs >= endMs) continue;
    if (pick === "average") {
      const samples = row.ok + row.warn + row.fail;
      if (row.avgDurationMs === null || !samples) continue;
      weighted += row.avgDurationMs * samples;
      weight += samples;
    } else {
      const next = pick === "min" ? row.valueMin : row.valueMax;
      if (next !== null) value = value === null ? next : Math[pick](value, next);
    }
  }
  return pick === "average" ? (weight ? Math.round(weighted / weight) : null) : value;
}

function overlaps(gap: { startMs: number; endMs: number }, startMs: number, endMs: number) {
  return gap.startMs < endMs && gap.endMs > startMs;
}

// Buckets follow the share series so both tabs read the same periods.
export function healthCharts(health: Health, starts: number[], bucketHours: number): ChartData[] {
  const enabled = new Set(enabledProbes(health));
  const span = bucketHours * HOUR;
  const chart = (title: CopyKey, unit: Unit, specs: Line[]): ChartData => {
    const lines = specs.filter(line => enabled.has(line.probe));
    const probes = new Set(lines.map(line => line.probe));
    return {
      title, unit, labels: lines.map(line => line.label),
      rows: starts.map(startMs => {
        const endMs = startMs + span;
        const gaps = [...probes].filter(probe => health.gaps.some(gap => gap.probe === probe && overlaps(gap, startMs, endMs)));
        return {
          startMs,
          values: lines.map(line => bucketValue(health.hourly, line, startMs, endMs)),
          ...(gaps.length ? { gaps } : {}),
        };
      }),
    };
  };
  return [
    chart("monitor.latency", "ms", [
      { label: "monitor.check.https", probe: "external", check: "https", pick: "average" },
      { label: "monitor.check.server", probe: "host", check: "server", pick: "average" },
      { label: "monitor.check.apache", probe: "host", check: "apache", pick: "average" },
    ]),
    chart("monitor.certDays", "days", [
      { label: "monitor.check.cert_file", probe: "host", check: "cert_file", pick: "min" },
      { label: "monitor.check.cert_external", probe: "external", check: "cert_external", pick: "min" },
    ]),
    chart("monitor.resources", "percent", [
      { label: "monitor.diskUsed", probe: "host", check: "disk", pick: "max" },
      { label: "monitor.memoryFree", probe: "host", check: "memory", pick: "min" },
    ]),
  ].filter(data => data.labels.length);
}

export function gapMinutes(health: Pick<Health, "gaps">, startMs: number, endMs: number): number {
  return Math.round(health.gaps.reduce((sum, gap) =>
    sum + Math.max(0, Math.min(gap.endMs, endMs) - Math.max(gap.startMs, startMs)), 0) / MINUTE);
}
