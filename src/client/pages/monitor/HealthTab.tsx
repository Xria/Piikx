import { isCopyKey, useCopy, type Copy } from "../../ui/copy";
import { probeNames, type Health, type LatestCheck, type Probe, type Snapshot } from "./api";
import { Chart } from "./Chart";
import { Metric } from "./Metric";
import { Status } from "./StatusMark";
import { checkStatus } from "./status";
import { decimal, milliseconds, percent, span, stamp } from "./format";
import {
  availabilitySamples, checkValueKinds, enabledProbes, gapMinutes, healthCharts, historyThrough, linkRates, probeChecks,
} from "./health";

function why(code: string, t: Copy["t"]) {
  const http = code.match(/^http_(\d{3})$/);
  if (http) return t("monitor.why.http", { code: http[1]! });
  const key = "monitor.why." + code;
  return isCopyKey(key) ? t(key) : code;
}

function checkValue(check: LatestCheck, t: Copy["t"]) {
  if (check.durationMs !== undefined) return milliseconds(check.durationMs);
  if (check.value === undefined) return "—";
  const n = decimal(check.value);
  switch (checkValueKinds[check.name]) {
    case "restarts": return t("monitor.restarts", { n });
    case "days": return t("monitor.days", { n });
    case "used": return t("monitor.used", { n });
    case "available": return t("monitor.available", { n });
    case "endpoints": return check.value ? t("monitor.unanswered", { n }) : t("monitor.answered");
    default: return n;
  }
}

function ProbePanel({ name, health }: { name: Probe; health: Health }) {
  const { t } = useCopy();
  const probe = health.probes[name];
  const through = probe.enabled ? historyThrough(probe, health.endMs) : null;
  const checks = new Map(probe.checks.map(check => [check.name, check]));
  return <section className="mon-panel mon-stack">
    <div className="mon-row">
      <h2>{t(`monitor.${name}`)}</h2>
      {!probe.enabled ? <Status state="waiting" label={t("monitor.notEnabled")} />
        : probe.stale && <Status state="fail" label={t("monitor.stale")} />}
    </div>
    {probe.enabled && <>
      <p className="mon-meta mon-row">
        <span>{t("monitor.lastReport", { time: stamp(probe.lastLiveAt) })}</span>
        {through !== null && <span>{t("monitor.historyThrough", { time: stamp(through) })}</span>}
        {probe.image && <code className="mon-filename">{probe.image}</code>}
      </p>
      <div className="mon-scroll" tabIndex={0}>
        <table aria-label={t(`monitor.${name}`)}>
          <thead><tr>
            {(["check", "state", "value", "since"] as const).map(key => <th key={key}>{t(`monitor.${key}`)}</th>)}
          </tr></thead>
          <tbody>{probeChecks[name].map(checkName => {
            const check = checks.get(checkName);
            if (checkName === "link" || (name === "external" && checkName.startsWith("stun_") && !check)) return null;
            const state = check ? checkStatus(probe.stale, check) : "waiting";
            const live = state !== "waiting" && check;
            return <tr key={checkName}>
              <th scope="row">{t(`monitor.check.${checkName}`)}</th>
              <td><Status state={state} label={live && check.reason
                ? `${t(`monitor.${state}`)} · ${why(check.reason, t)}` : undefined} /></td>
              <td>{live ? checkValue(check, t) : "—"}</td>
              <td>{live && check.statusSince != null ? span(health.endMs - check.statusSince, t) : "—"}</td>
            </tr>;
          })}</tbody>
        </table>
      </div>
    </>}
  </section>;
}

function LinkQuality({ health }: { health: Health }) {
  const { t } = useCopy();
  const probe = health.probes.external;
  if (!probe.enabled) return null;
  const latest = probe.checks.find(check => check.name === "link");
  const state = latest ? checkStatus(probe.stale, latest) : "waiting";
  const report = health.link.find(row => row.check === "report");
  return <section className="mon-panel mon-stack">
    <div className="mon-row">
      <h2>{t("monitor.check.link")}</h2>
      <Status state={state} label={state === "warn" && latest?.reason ? why(latest.reason, t) : undefined} />
    </div>
    <div className="mon-scroll" tabIndex={0}>
      <table aria-label={t("monitor.check.link")}>
        <thead><tr>
          {(["check", "firstFailure", "retrySuccess", "retries"] as const).map(key =>
            <th key={key}>{t(`monitor.${key}`)}</th>)}
        </tr></thead>
        <tbody>{health.link.map(row => {
          if (row.check === "report") return null;
          const rates = linkRates(row);
          return <tr key={row.check}>
            <th scope="row">{t(`monitor.check.${row.check}`)}</th>
            <td>{percent(rates.firstFailure)} <span className="mon-meta">({row.firstFailed}/{row.samples})</span></td>
            <td>{percent(rates.retrySuccess)} {row.retried > 0 &&
              <span className="mon-meta">({row.recovered}/{row.retried})</span>}</td>
            <td>{row.retries}</td>
          </tr>;
        })}</tbody>
      </table>
    </div>
    <p className="mon-row mon-meta">
      {report && <span>{t("monitor.reportMiss", { rate: percent(linkRates(report).firstFailure),
        failed: String(report.firstFailed), total: String(report.samples) })}</span>}
      <span>{t("monitor.retryNote")}</span>
    </p>
  </section>;
}

function Incidents({ health }: { health: Health }) {
  const { t } = useCopy();
  const { incidents } = health;
  return <section className="mon-panel mon-stack">
    <h2>{t("monitor.incidents")}</h2>
    {!incidents.length ? <p className="mon-meta">{t("monitor.noIncidents")}</p> :
      <div className="mon-scroll" tabIndex={0}>
        <table aria-label={t("monitor.incidents")}>
          <thead><tr>
            {(["start", "end", "lasted", "probe", "check", "level", "reason"] as const)
              .map(key => <th key={key}>{t(`monitor.${key}`)}</th>)}
          </tr></thead>
          <tbody>{incidents.map(incident => <tr key={incident.id}>
            <td>{stamp(incident.startMs)}</td>
            <td>{incident.endMs === null ? t("monitor.ongoing") : stamp(incident.endMs)}</td>
            <td>{span((incident.endMs ?? health.endMs) - incident.startMs, t)}</td>
            <td>{t(`monitor.${incident.probe}`)}</td>
            <td>{t(`monitor.check.${incident.check}`)}</td>
            <td><Status state={incident.level} /></td>
            <td>{why(incident.reason, t)}</td>
          </tr>)}</tbody>
        </table>
      </div>}
  </section>;
}

function Gaps({ health }: { health: Health }) {
  const { t } = useCopy();
  if (!health.gaps.length) return null;
  return <section className="mon-panel mon-stack">
    <h2>{t("monitor.gaps")}</h2>
    <div className="mon-scroll" tabIndex={0}>
      <table aria-label={t("monitor.gaps")}>
        <thead><tr>
          {(["probe", "start", "end", "lasted"] as const).map(key => <th key={key}>{t(`monitor.${key}`)}</th>)}
        </tr></thead>
        <tbody>{health.gaps.map(gap => <tr key={gap.probe + gap.startMs}>
          <td>{t(`monitor.${gap.probe}`)}</td>
          <td>{stamp(gap.startMs)}</td>
          <td>{stamp(gap.endMs)}</td>
          <td>{span(gap.endMs - gap.startMs, t)}</td>
        </tr>)}</tbody>
      </table>
    </div>
  </section>;
}

export function HealthTab({ health, series }: Pick<Snapshot, "health" | "series">) {
  const { t } = useCopy();
  const enabled = enabledProbes(health);
  if (!enabled.length) {
    return <section className="mon-panel"><p className="mon-meta">{t("monitor.healthOff")}</p></section>;
  }
  const open = health.incidents.filter(incident => incident.endMs === null && incident.level === "fail").length;
  const missing = gapMinutes(health, health.startMs, health.endMs);
  return <div className="mon-stack">
    <dl className="mon-panel mon-metrics">
      {enabled.map(name => <Metric key={name} title={t(`monitor.availability.${name}`)}
        value={percent(health.probes[name].availability)}
        detail={t("monitor.samples", { n: String(availabilitySamples(health.hourly, name)) })} />)}
      <Metric title={t("monitor.openIncidents")} value={open} />
      <Metric title={t("monitor.missing")} value={missing ? span(missing * 60000, t) : t("monitor.none")} />
    </dl>
    <div className="mon-grid">
      {probeNames.map(name => <ProbePanel key={name} name={name} health={health} />)}
    </div>
    <LinkQuality health={health} />
    <div className="mon-grid">
      {healthCharts(health, series.buckets.map(bucket => bucket.startMs), series.bucketHours)
        .map(chart => <Chart key={chart.title} data={chart} hours={series.bucketHours} />)}
    </div>
    <Incidents health={health} />
    <Gaps health={health} />
  </div>;
}
