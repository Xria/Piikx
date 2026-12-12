import { useCopy, isCopyKey, type Copy } from "../../ui/copy";
import type { Snapshot } from "./api";
import { Chart } from "./Chart";
import { Metric } from "./Metric";
import { Deliveries, Status } from "./StatusMark";
import { decimal, milliseconds, percent, stamp } from "./format";
import { routeLabels, shareCharts } from "./sharing";

function reason(code: string, t: Copy["t"]) {
  const key = "monitor." + code;
  return isCopyKey(key) ? t(key) : code || t("monitor.unknown");
}

function Overview({ overview: o }: Pick<Snapshot, "overview">) {
  const { t } = useCopy();
  const { agora, firstFrame } = o;
  return <dl className="mon-panel mon-metrics">
    <Metric title={t("monitor.successRate")} value={percent(o.successRate)}
      detail={t("monitor.samples", { n: String(o.successSamples) })} />
    <Metric title={t("monitor.successAndFailure")} value={`${o.watchSuccess} / ${o.watchFail}`} />
    <Metric title={t("monitor.hostFailures")} value={o.hostFailures}
      detail={t("monitor.shareStarts", { n: String(o.shareStarts) })} />
    <Metric title={t("monitor.breaks")} value={`${o.interrupted} / ${o.recovered}`} />
    <Metric title={t("monitor.directShare")} value={percent(o.directShare)} />
    <Metric title={t("monitor.median")} value={milliseconds(firstFrame.p50Ms, firstFrame.p50AboveMax)} />
    <Metric title={t("monitor.rooms")} value={o.online.shares} />
    <Metric title={t("monitor.viewers")} value={o.online.viewers} />
    {agora && <Metric title={t("monitor.usage")} value={agora.unavailable ? "—" : t("monitor.minutes", {
      used: decimal(agora.usedSeconds / 60), budget: decimal(agora.budgetSeconds / 60),
    })} detail={(agora.unavailable || agora.exhausted) &&
      <Status state="warn" label={t(agora.unavailable ? "monitor.unmetered" : "monitor.exhausted")} />} />}
  </dl>;
}

function FailureTable({ recent }: Pick<Snapshot["failures"], "recent">) {
  const { t } = useCopy();
  return <section className="mon-panel mon-stack">
    <h2>{t("monitor.recent")}</h2>
    {!recent.length ? <p className="mon-meta">{t("monitor.emptyFailures")}</p> :
      <div className="mon-scroll" tabIndex={0}>
        <table aria-label={t("monitor.recent")}>
          <thead><tr>
            {(["time", "room", "who", "policy", "tried", "reason", "report"] as const)
              .map(key => <th key={key}>{t(`monitor.${key}`)}</th>)}
          </tr></thead>
          <tbody>{recent.map((failure, index) => {
            const { reportFilename, nearbyReportFilename, eventType } = failure;
            return <tr key={index}>
              <td>{stamp(failure.timestampMs)}</td>
              <td><code>{failure.room}</code></td>
              <td>{eventType === "host_share_failed" ? t("common.host") : t("monitor.viewer", { n: String(failure.viewerSeq) })}</td>
              <td>{failure.routePolicy || "—"}</td>
              <td className="mon-wrap">{failure.attemptedRoutes.map(route => t(routeLabels[route])).join(" → ") || "—"}</td>
              <td>{reason(failure.reason, t)}
                {eventType === "viewer_watch_lost" && <div className="mon-meta">{t("monitor.lost")}</div>}
              </td>
              <td className="mon-wrap">
                {!reportFilename && nearbyReportFilename && <div className="mon-meta">{t("monitor.nearby")}</div>}
                <code className="mon-filename">{reportFilename || nearbyReportFilename || "—"}</code>
              </td>
            </tr>;
          })}</tbody>
        </table>
      </div>}
  </section>;
}

export function ShareTab({ overview, failures, series }: Snapshot) {
  const { t } = useCopy();
  const { selfCheck } = overview;
  const { reasons } = failures;
  const total = reasons.reduce((sum, row) => sum + row.count, 0);
  return <div className="mon-stack">
    <Overview overview={overview} />
    <div className="mon-grid">
      {shareCharts(series).map(chart => <Chart key={chart.title} data={chart} hours={series.bucketHours} />)}
      <section className="mon-panel mon-stack">
        <h2>{t("monitor.reasons")}</h2>
        {reasons.length ? <ul className="mon-list">
          {reasons.map(row => <li key={row.reason}>
            <div className="mon-row">{reason(row.reason, t)}<b>{row.count}</b></div>
            <div className="mon-bar"><div style={{ width: 100 * row.count / total + "%" }} /></div>
          </li>)}
        </ul> : <p className="mon-meta">{t("monitor.emptyFailures")}</p>}
      </section>
    </div>
    <FailureTable recent={failures.recent} />
    <section className="mon-panel mon-stack">
      <h2>{t("monitor.self")}</h2>
      <div className="mon-grid">
        <dl className="mon-row">
          <Metric title={t("monitor.dropped")} value={selfCheck.eventsDropped} />
          <Metric title={t("monitor.written")} value={stamp(selfCheck.lastWriteMs)} />
        </dl>
        <div className="mon-stack">
          <h3>{t("monitor.latest")}</h3>
          <Deliveries targets={selfCheck.targets} />
        </div>
      </div>
    </section>
  </div>;
}
