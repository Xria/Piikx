import type { Health, LatestCheck, Probe, Snapshot } from "./api";
import { enabledProbes, probeChecks } from "./health";

export function checkStatus(stale: boolean, check: LatestCheck) {
  return stale || check.waiting || !check.status ? "waiting" : check.status;
}

type Cause = { stale: Probe } | `monitor.check.${LatestCheck["name"]}` | "monitor.dropped" | "monitor.failed";

export function overallStatus({ probes, incidents }: Pick<Health, "probes" | "incidents">,
  self: Snapshot["overview"]["selfCheck"]): { state: "ok" | "warn" | "fail"; causes: Cause[] } {
  const stale: Cause[] = [];
  const failures: Cause[] = [];
  const warnings: Cause[] = [];
  for (const name of enabledProbes({ probes })) {
    const probe = probes[name];
    if (probe.stale) stale.push({ stale: name });
    const open = incidents.filter(i => i.probe === name && i.endMs === null);
    for (const check of probeChecks[name]) {
      const latest = probe.checks.find(c => c.name === check);
      // Only the server knows when consecutive failures have opened an incident.
      if (open.some(i => i.check === check && i.level === "fail")) {
        failures.push(`monitor.check.${check}`);
      } else if (open.some(i => i.check === check) || (!probe.stale && latest && checkStatus(probe.stale, latest) !== "ok")) {
        warnings.push(`monitor.check.${check}`);
      }
    }
  }
  if (stale.length || failures.length) return { state: "fail", causes: [...stale, ...failures] };
  if (self.eventsDropped > 0) warnings.push("monitor.dropped");
  if (self.targets.some(target => target.lastDelivery?.status === "failed")) warnings.push("monitor.failed");
  return { state: warnings.length ? "warn" : "ok", causes: warnings };
}
