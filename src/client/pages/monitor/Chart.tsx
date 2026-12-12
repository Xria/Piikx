import { useId, useState, type PointerEvent } from "react";
import { Btn } from "../../components/living/primitives";
import { useCopy } from "../../ui/copy";
import { measurement, stamp, decimal } from "./format";
import { plot, height, type ChartData, type ChartRow } from "./plot";
import "./chart.css";

export function Chart({ data, hours }: { data: ChartData; hours: number }) {
  const { t } = useCopy();
  const id = useId();
  const [table, setTable] = useState(false);
  const [cursor, setCursor] = useState<number>();
  const { rows, labels, unit } = data;
  const { lines, min, max, x, y, empty } = plot(data);
  const title = t(data.title);
  const values = (row: ChartRow) => row.values.map((value, i) => measurement(value, unit, t, row.above?.[i]));
  const gaps = (row: ChartRow) => row.gaps?.map(name => t(`monitor.${name}`)).join(", ");
  const hasGaps = rows.some(row => row.gaps?.length);
  const last = rows.length - 1;
  const index = cursor ?? last;
  const row = rows[index];
  const point = row?.values.find(value => value !== null);
  const details = row ? values(row).map((value, i) => [t(labels[i]), value]) : [];
  if (row?.samples !== undefined) details.push([t("monitor.sampleCount"), String(row.samples)]);
  if (row?.gaps?.length) details.push([t("monitor.gap"), gaps(row)!]);
  const focusTime = row && stamp(row.startMs).slice(0, -3);

  function hover(event: PointerEvent<HTMLInputElement>) {
    if (event.pointerType === "touch") return;
    const { left, width } = event.currentTarget.getBoundingClientRect();
    setCursor(Math.max(0, Math.min(last, Math.floor((event.clientX - left) * rows.length / width))));
  }

  return <section className="mon-panel mon-chart" aria-labelledby={id}>
    <div className="mon-row">
      <h2 id={id}>{title}</h2>
      <span className="mon-meta">
        {unit === "days" ? t("monitor.unitDays") : unit === "ms" ? t("monitor.unitMs") : unit === "percent" ? "%" : ""}
        {" "}{hours === 24 ? t("monitor.daily") : t("monitor.perBucket", { n: String(hours) })}
      </span>
      <Btn icon="chevron" size="dense" quiet title="monitor.table" cap="monitor.table" expanded={table}
        controls={id + "-data"} onClick={() => setTable(!table)} />
    </div>
    <div className="mon-row mon-legend">
      {lines.length > 1 && lines.map(line => <span key={line.label}>
        <i style={{ background: line.color }} />{t(line.label)}
      </span>)}
      {hasGaps && <span><i className="mon-gap" />{t("monitor.gap")}</span>}
    </div>
    <div className="mon-plot" style={{ height }}>
      <div className="mon-scale" aria-hidden="true">
        <span>{decimal(max)}</span>
        {(unit !== "count" || (min + max) % 2 === 0) && <span>{decimal((min + max) / 2)}</span>}
        <span>{decimal(min)}</span>
      </div>
      <div className="mon-graph">
        {rows.map((r, i) => r.gaps?.length ? <span key={i} className="mon-gap"
          style={{ left: 100 * i / rows.length + "%", width: 100 / rows.length + "%" }} /> : null)}
        <svg viewBox={`0 0 100 ${height}`} preserveAspectRatio="none" aria-hidden="true">
          {[0, height / 2, height].map(top => <path key={top} d={`M0 ${top}H100`} stroke="var(--line)" />)}
          {lines.map(({ path, dots, color, label }) => <g key={label} fill="none" stroke={color} strokeLinecap="round" strokeLinejoin="round">
            <path d={path} strokeWidth="2" vectorEffect="non-scaling-stroke" />
            {dots && <path d={dots} strokeWidth="7" vectorEffect="non-scaling-stroke" />}
          </g>)}
        </svg>
        {empty && <span className="mon-no-data">{t("monitor.noSamples")}</span>}
        <div className="mon-times" aria-hidden="true">
          {[0, Math.floor(last / 2), last].map(i => <span key={i}>{stamp(rows[i].startMs, hours === 1 ? "clock" : "date")}</span>)}
        </div>
        <input type="range" min={0} max={last} value={index} aria-label={title}
          aria-valuetext={[focusTime, ...details.map(pair => pair.join(" "))].join(", ")}
          onPointerMove={hover} onPointerEnter={hover}
          onPointerLeave={event => { if (!event.currentTarget.matches(":focus-visible")) setCursor(undefined); }}
          onFocus={event => setCursor(event.currentTarget.valueAsNumber)}
          onChange={event => setCursor(event.currentTarget.valueAsNumber)}
          onKeyDown={event => { if (event.key === "Escape") setCursor(undefined); }}
          onBlur={() => setCursor(undefined)} />
        {cursor !== undefined && <>
          <span className="mon-cross-x" style={{ left: x(index) + "%" }} />
          {point !== undefined && <span className="mon-cross-y" style={{ top: y(point) }} />}
          <div className="mon-tip" role="tooltip" style={index < last / 2 ? { right: 0 } : { left: 0 }}>
            <strong>{focusTime}</strong>
            {details.map(([key, value]) => <div key={key}><span>{key}</span><b>{value}</b></div>)}
          </div>
        </>}
      </div>
      <div className="mon-ends" aria-hidden="true">
        {lines.map(({ label, end, color }) => end && <span key={label} style={{ top: end.top }}>
          <i style={{ background: color }} />{t(label)}
        </span>)}
      </div>
    </div>
    {data.note && <p className="mon-meta">{t(data.note)}</p>}
    <div id={id + "-data"} hidden={!table} className="mon-scroll" tabIndex={0}>
      <table aria-label={title}>
        <thead><tr>
          <th>{t("monitor.period")}</th>
          {labels.map(label => <th key={label}>{t(label)}</th>)}
          {rows[0]?.samples !== undefined && <th>{t("monitor.sampleCount")}</th>}
          {hasGaps && <th>{t("monitor.gap")}</th>}
        </tr></thead>
        <tbody>{rows.map(r => <tr key={r.startMs}>
          <th scope="row">{stamp(r.startMs).slice(0, -3)}</th>
          {values(r).map((value, i) => <td key={i}>{value}</td>)}
          {r.samples !== undefined && <td>{r.samples}</td>}
          {hasGaps && <td>{gaps(r) || "—"}</td>}
        </tr>)}</tbody>
      </table>
    </div>
  </section>;
}
