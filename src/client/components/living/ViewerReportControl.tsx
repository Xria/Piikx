import type { HostViewerReportsControl, ViewerReportEntryStatus } from "../../lib/use-host-viewer-reports";
import { formatUtc8Iso } from "../../lib/utc8";
import { visualViewerReportCopy } from "../../locales/visual";
import { useCopy } from "../../ui/copy";
import { Btn } from "./primitives";
import { Tooltip } from "./Tooltip";

type ViewerReportCopyKey = keyof typeof visualViewerReportCopy;

const STATUS_COPY = {
  waiting: "debug.viewerReports.waiting",
  saved: "debug.viewerReports.saved",
  "debug-disabled": "debug.viewerReports.debugDisabled",
  unsupported: "debug.viewerReports.unsupported",
  failed: "debug.viewerReports.failed",
  disconnected: "debug.viewerReports.disconnected",
  timeout: "debug.viewerReports.timeout",
} as const satisfies Record<ViewerReportEntryStatus, ViewerReportCopyKey>;

const REJECTION_COPY = {
  unavailable: "debug.viewerReports.unavailable",
  disconnected: "debug.viewerReports.requestDisconnected",
  timeout: "debug.viewerReports.requestTimeout",
} as const satisfies Record<NonNullable<HostViewerReportsControl["rejection"]>, ViewerReportCopyKey>;

export function ViewerReportButton({ control }: { control: HostViewerReportsControl }) {
  const { t, vis } = useCopy();
  const cooling = control.cooldownSeconds > 0;
  const title = cooling ? "debug.viewerReports.cooldown" : "debug.viewerReports.action";
  const seconds = String(control.cooldownSeconds);
  const vars = cooling ? { seconds } : undefined;
  const label = t(title, vars);
  return <Tooltip kind="hint-debug-export" text={vis ? undefined : label} place="below" align="end">
    <Btn size="compact" quiet icon="save" title={title} titleVars={vars}
      cap={cooling ? undefined : "debug.viewerReports.action"}
      iconOverlay={cooling && <span className={vis ? "lr-viewer-report-countdown" : "lr-cap"} aria-hidden="true">
        {vis ? visualViewerReportCopy["debug.viewerReports.cooldown"].replace("{seconds}", seconds) : label}
      </span>}
      busy={control.requesting} disabled={!control.connected || control.requesting || cooling} onClick={control.onCollect} />
  </Tooltip>;
}

export function ViewerReportResults({ control }: { control: HostViewerReportsControl }) {
  const { t, vis } = useCopy();
  const { hasRound, rejection, entries } = control;
  if (!hasRound && rejection === null) return null;

  function copy(key: ViewerReportCopyKey, vars?: Record<string, string>) {
    const label = t(key, vars);
    if (!vis) return label;
    let visual: string = visualViewerReportCopy[key];
    for (const [name, value] of Object.entries(vars ?? {})) visual = visual.replace(`{${name}}`, () => value);
    return <>
      <span aria-hidden="true">{visual}</span>
      <span className="visually-hidden">{label}</span>
    </>;
  }

  const saved = entries.filter(entry => entry.status === "saved").length;
  const collecting = entries.some(entry => entry.status === "waiting");
  return <section className="lr-viewer-report-results" aria-live="polite">
    {rejection !== null && <p className="lr-viewer-report-rejection">{copy(REJECTION_COPY[rejection])}</p>}
    {hasRound && <p className="lr-viewer-report-summary">
      {entries.length === 0 ? copy("debug.viewerReports.empty") : copy(
        collecting ? "debug.viewerReports.collecting" : "debug.viewerReports.complete",
        { saved: String(saved), total: String(entries.length) },
      )}
    </p>}
    {entries.length > 0 && <ul className="lr-viewer-report-entries">
      {entries.map(entry => <li key={entry.id} className="lr-viewer-report-entry">
        <b className="lr-viewer-report-name" title={entry.viewerName}>{entry.viewerName}</b>
        <span className="lr-viewer-report-status" data-status={entry.status}>{copy(STATUS_COPY[entry.status])}</span>
        {entry.status === "saved" && <>
          {entry.savedAt && <time className="lr-viewer-report-time" dateTime={entry.savedAt}>
            {formatUtc8Iso(Date.parse(entry.savedAt)).slice(11, 19)} +08:00
          </time>}
          {entry.filename && <span className="lr-viewer-report-filename" title={entry.filename}>{entry.filename}</span>}
        </>}
      </li>)}
    </ul>}
  </section>;
}
