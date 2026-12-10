// Host-facing Agora quota arithmetic. The server owns the metered seconds;
// these helpers only round them for display and avoid drifting totals.

/** Standard minutes already spent, rounded up so the Host never sees a figure
 *  smaller than the meter's. */
export function usedStandardMinutes(usedSeconds: number): number {
  return Math.max(0, Math.ceil(usedSeconds / 60));
}

/** Standard minutes still available, rounded down. With the used figure above
 *  the two add up to the configured budget for any whole-minute budget. */
export function remainingStandardMinutes(usedSeconds: number, budgetSeconds: number): number {
  return Math.max(0, Math.floor((budgetSeconds - usedSeconds) / 60));
}

/** The configured budget in whole minutes. */
export function budgetStandardMinutes(budgetSeconds: number): number {
  return Math.max(0, Math.round(budgetSeconds / 60));
}

/** Per-share minutes; a short broadcast reports one minute once it spent any. */
export function shareStandardMinutes(shareSeconds: number): number {
  return shareSeconds > 0 ? Math.max(1, Math.ceil(shareSeconds / 60)) : 0;
}

/** The month after a meter month label ("2026-12" -> "2027-01"). */
export function nextUsageMonth(month: string): string {
  const [year, value] = month.split("-").map(Number);
  if (!Number.isFinite(year) || !Number.isFinite(value) || value < 1 || value > 12) return month;
  return value === 12 ? `${year + 1}-01` : `${year}-${String(value + 1).padStart(2, "0")}`;
}

/** Localized month label; falls back to the raw meter label. */
export function formatUsageMonth(month: string, tag: string): string {
  const date = new Date(`${month}-01T00:00:00Z`);
  if (Number.isNaN(date.getTime())) return month;
  return new Intl.DateTimeFormat(tag, { year: "numeric", month: "long", timeZone: "UTC" }).format(date);
}

/** The moment the budget resets: the first instant of the following month. */
export function formatUsageReset(month: string, tag: string): string {
  const [year, value] = month.split("-").map(Number);
  if (!Number.isFinite(year) || !Number.isFinite(value) || value < 1 || value > 12) return month;
  const date = new Date(Date.UTC(value === 12 ? year + 1 : year, value === 12 ? 0 : value, 1));
  return new Intl.DateTimeFormat(tag, {
    year: "numeric", month: "long", day: "numeric", timeZone: "UTC",
  }).format(date);
}

export function formatMinutes(minutes: number): string {
  return minutes.toLocaleString("en-US");
}
