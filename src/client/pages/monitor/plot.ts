import type { CopyKey } from "../../ui/copy";
import type { Probe } from "./api";
import type { Unit } from "./format";

export interface ChartRow {
  startMs: number;
  values: (number | null)[];
  above?: (boolean | undefined)[];
  samples?: number;
  gaps?: Probe[];
}

export interface ChartData {
  title: CopyKey;
  labels: CopyKey[];
  rows: ChartRow[];
  unit: Unit;
  note?: CopyKey;
}

export const height = 152;

// Rounds an axis end up to a readable value so the middle tick is readable too.
export function niceCeil(value: number) {
  if (value <= 0) return 0;
  const step = 10 ** Math.floor(Math.log10(value));
  const nice = [1, 1.2, 1.5, 2, 2.5, 3, 4, 5, 6, 8, 10].find(factor => factor * step >= value - 1e-9)!;
  return nice * step;
}

export function plot({ labels, rows, unit }: ChartData) {
  const points = rows.flatMap(row => row.values.filter(value => value !== null));
  const min = -niceCeil(-Math.min(0, ...points));
  const max = niceCeil(Math.max(unit === "percent" ? 100 : 1, ...points));
  const x = (index: number) => 100 * (index + .5) / rows.length;
  const y = (value: number) => height * (max - value) / (max - min);
  const lines = labels.map((label, col) => {
    let path = "";
    let dots = "";
    let end: { x: number; y: number; top: number } | undefined;
    const present = (i: number) => rows[i]?.values[col] != null;
    rows.forEach(({ values }, i) => {
      const value = values[col];
      if (value === null) return;
      const top = y(value);
      end = { x: x(i), y: top, top };
      path += (present(i - 1) ? "L" : "M") + x(i) + " " + top;
      // A sample between two missing buckets has no segment; draw it as a marker.
      if (!present(i - 1) && !present(i + 1)) dots += "M" + x(i) + " " + top + "h0";
    });
    return { label, path, dots, end, color: ["var(--pawn-1)", "var(--pawn-5)", "var(--pawn-4)", "var(--pawn-3)"][col] };
  });
  // Stack coincident labels without moving the underlying points.
  const ends = lines.map(line => line.end).filter(end => end !== undefined).sort((a, b) => a.y - b.y);
  let floor = 0;
  ends.forEach((end, i) => {
    end.top = Math.min(height - (ends.length - 1 - i) * 22, Math.max(floor, end.y));
    floor = end.top + 22;
  });
  return { lines, min, max, x, y, empty: !points.length };
}
