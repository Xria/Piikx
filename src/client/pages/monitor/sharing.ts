import type { CopyKey } from "../../ui/copy";
import type { Series } from "./api";
import type { ChartData } from "./plot";

// The console formats whole minutes with thousands separators.
export function parseRemainingMinutes(input: string, budget: number) {
  const text = input.trim();
  if (!/^(?:\d+|\d{1,3}(?:,\d{3})+)$/.test(text)) return null;
  const minutes = Number(text.replaceAll(",", ""));
  return minutes <= budget ? minutes : null;
}

export function shareCharts({ buckets }: Series): ChartData[] {
  return [
    {
      title: "monitor.counts", labels: ["monitor.success", "monitor.failure"], unit: "count",
      rows: buckets.map(b => ({ startMs: b.startMs, values: [b.watchSuccess, b.watchFail] })),
    },
    {
      title: "monitor.successRate", labels: ["monitor.successRate"], unit: "percent",
      rows: buckets.map(({ startMs, watchSuccess, watchFail }) => {
        const samples = watchSuccess + watchFail;
        return { startMs, samples, values: [samples ? 100 * watchSuccess / samples : null] };
      }),
    },
    {
      title: "monitor.routes", labels: ["monitor.direct", "monitor.relay", "monitor.sfu", "monitor.agora"], unit: "count",
      rows: buckets.map(({ startMs, routes }) => ({ startMs, values: [routes.direct, routes.relay, routes.sfu, routes.agora] })),
    },
    {
      title: "monitor.frame", labels: ["monitor.p50", "monitor.p90"], unit: "ms", note: "monitor.approx",
      rows: buckets.map(({ startMs, firstFrame: frame, watchSuccess }) => ({
        startMs, values: watchSuccess < 5 ? [null, null] : [frame.p50Ms, frame.p90Ms],
        above: [frame.p50AboveMax, frame.p90AboveMax],
      })),
    },
    {
      title: "monitor.interruptions", labels: ["monitor.interruptions", "monitor.recovered", "monitor.lost"], unit: "count",
      rows: buckets.map(b => ({ startMs: b.startMs, values: [b.interrupted, b.recovered, b.lost] })),
    },
  ];
}

export const routeLabels: Record<string, CopyKey> = {
  direct: "monitor.direct", relay: "monitor.relay", sfu: "monitor.sfu", agora: "monitor.agora",
};
