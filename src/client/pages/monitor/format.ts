import type { Copy } from "../../ui/copy";

export type Unit = "count" | "percent" | "ms" | "days";

export function decimal(value: number) {
  return String(Math.round(value * 100) / 100);
}

export function percent(ratio: number | null) {
  return ratio === null ? "—" : decimal(100 * ratio) + "%";
}

export function milliseconds(value: number | null, above = false) {
  return value === null ? "—" : (above ? "> " : "") + decimal(value) + " ms";
}

export function measurement(value: number | null, unit: Unit, t: Copy["t"], above?: boolean) {
  if (value === null) return "—";
  switch (unit) {
    case "ms": return milliseconds(value, above);
    case "days": return t("monitor.days", { n: decimal(value) });
    case "percent": return decimal(value) + "%";
    case "count": return decimal(value);
  }
}

// Monitor windows, the digest and probe history all use UTC+8.
export function stamp(ms: number | null, part: "time" | "date" | "clock" | "full" = "full") {
  if (ms === null) return "—";
  const iso = new Date(ms + 8 * 3600000).toISOString();
  const date = iso.slice(5, 10);
  const time = iso.slice(11, 19);
  if (part === "date") return date;
  if (part === "clock") return time.slice(0, 5);
  if (part === "time") return time;
  return date + " " + time;
}

// Durations of outages, gaps and current states, at most two units.
export function span(ms: number, t: Copy["t"]) {
  const minutes = Math.max(0, Math.floor(ms / 60000));
  const days = Math.floor(minutes / 1440);
  const hours = Math.floor(minutes % 1440 / 60);
  if (days) return t("monitor.spanDays", { d: String(days), h: String(hours) });
  if (hours) return t("monitor.spanHours", { h: String(hours), m: String(minutes % 60) });
  return minutes ? t("monitor.spanMinutes", { m: String(minutes) }) : t("monitor.spanUnderMinute");
}
