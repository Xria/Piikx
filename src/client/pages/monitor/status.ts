import { probeNames, type Health, type LatestCheck, type Snapshot } from "./api";

export function checkStatus(stale: boolean, check: LatestCheck) {
  return stale || check.waiting || !check.status ? "waiting" : check.status;
}

export function overallStatus({ probes, incidents }: Pick<Health, "probes" | "incidents">,
  self: Snapshot["overview"]["selfCheck"]) {
  let warning = self.eventsDropped > 0 || self.targets.some(target => target.lastDelivery?.status === "failed");
  for (const name of probeNames) {
    const probe = probes[name];
    if (!probe.enabled) continue;
    if (probe.stale || incidents.some(i => i.probe === name && i.level === "fail" && i.endMs === null)) return "fail";
    for (const check of probe.checks) {
      const status = checkStatus(probe.stale, check);
      if (status === "fail") return "fail";
      if (status !== "ok") warning = true;
    }
  }
  return warning ? "warn" : "ok";
}
