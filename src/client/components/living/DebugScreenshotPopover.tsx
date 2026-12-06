import { useLayoutEffect, useRef, type RefObject } from "react";
import type { ServerMessage } from "../../../shared/protocol";
import { visualScreenshotCopy } from "../../locales/visual";
import { useCopy } from "../../ui/copy";
import { Btn } from "./primitives";
import { useAnchoredPopover } from "./use-anchored-popover";
import "./floating-panel.css";
import "./playback-controls.css";

type ScreenshotReady = Extract<ServerMessage, { type: "debug-screenshot-ready" }>;
type DebugScreenshotColorSpace = NonNullable<ScreenshotReady["colorSpace"]>;

/** A screenshot round captures single frames; a clip round records each Viewer briefly. */
export type DebugCaptureKind = "frame" | "clip";

export interface DebugScreenshotEntry {
  id: string;
  role: "host-source" | "host-preview" | "viewer";
  viewerName?: string;
  status: "waiting" | "download-started" | "no-frame" | "timeout" | "failed" |
    "legacy-unsupported" | "app-unsupported" | "source-unavailable" | "disconnected" |
    "recording" | "transferring" | "record-unsupported" | "record-failed" | "p2p-failed" | "transfer-failed";
  width?: number;
  height?: number;
  sourceKind?: "sdr" | "hdr" | "browser";
  codec?: string;
  route?: "p2p" | "sfu" | "agora";
  colorSpace?: DebugScreenshotColorSpace;
  /** Clip transfer progress, 0–100. */
  progress?: number;
  bytes?: number;
  durationMs?: number;
  frames?: number;
  filename?: string;
  blob?: Blob;
}

export interface DebugScreenshotControl {
  cooldownSeconds: number;
  delaySeconds: number;
  pendingDelaySeconds: number;
  /** Which action the running countdown belongs to. */
  pendingKind?: DebugCaptureKind;
  resultsOpen: boolean;
  resultsKind?: DebugCaptureKind;
  entries: readonly DebugScreenshotEntry[];
  noViewers?: boolean;
  /** Present when the page can request Viewer clips. */
  clipSeconds?: number;
  clipActive?: boolean;
  onCapture: () => void;
  onChangeDelaySeconds: (seconds: number) => void;
  onDelayedCapture: () => void;
  onDelayedClip?: () => void;
  onChangeClipSeconds?: (seconds: number) => void;
  onToggleResults: () => void;
  onCloseResults: () => void;
  onRedownload: (entryId: string) => void;
}

const STATUS_COPY = {
  waiting: "debug.screenshot.waiting",
  "download-started": "debug.screenshot.downloadStarted",
  "no-frame": "debug.screenshot.noFrame",
  timeout: "debug.screenshot.timeout",
  failed: "debug.screenshot.failed",
  "legacy-unsupported": "debug.screenshot.legacyUnsupported",
  "app-unsupported": "debug.screenshot.appUnsupported",
  "source-unavailable": "debug.screenshot.sourceUnavailable",
  disconnected: "debug.screenshot.disconnected",
  recording: "debug.screenshot.recording",
  transferring: "debug.screenshot.transferring",
  "record-unsupported": "debug.screenshot.recordUnsupported",
  "record-failed": "debug.screenshot.recordFailed",
  "p2p-failed": "debug.screenshot.p2pFailed",
  "transfer-failed": "debug.screenshot.transferFailed",
} as const satisfies Record<DebugScreenshotEntry["status"], keyof typeof visualScreenshotCopy>;

const ROLE_COPY = {
  "host-source": "debug.screenshot.hostSource",
  "host-preview": "debug.screenshot.hostPreview",
  viewer: "debug.screenshot.viewer",
} as const;

function screenshotDetails({ width, height, sourceKind, codec, route, colorSpace, durationMs, frames, bytes }: DebugScreenshotEntry): string {
  const color = colorSpace?.matrix ?? colorSpace?.primaries ?? colorSpace?.transfer;
  const range = colorSpace?.fullRange === undefined ? undefined : colorSpace.fullRange ? "full" : "limited";
  const seconds = durationMs === undefined ? undefined : durationMs / 1_000;
  return [
    width !== undefined && height !== undefined ? `${width}×${height}` : undefined,
    sourceKind === "browser" ? "Browser" : sourceKind?.toUpperCase(),
    codec?.replace(/^video\//i, "").toUpperCase(),
    route === "agora" ? "Agora" : route?.toUpperCase(),
    [color, range].filter(Boolean).join(" / "),
    seconds === undefined ? undefined : `${seconds.toFixed(1)}s`,
    // Presented frames per second show at a glance whether the Viewer stalled.
    seconds && frames !== undefined ? `${Math.round(frames / seconds)} fps` : undefined,
    bytes === undefined ? undefined : `${(bytes / 1_000_000).toFixed(1)} MB`,
  ].filter(Boolean).join(" · ");
}

export function DebugScreenshotButtons({ control, resultsId, captions = false }: {
  control: DebugScreenshotControl;
  resultsId: string;
  captions?: boolean;
}) {
  const { t, vis } = useCopy();
  const visual = (key: keyof typeof visualScreenshotCopy, vars: Record<string, string> = {}) =>
    Object.entries(vars).reduce((text, [name, value]) => text.replace(`{${name}}`, value), visualScreenshotCopy[key]);
  const active = control.clipActive === true;
  const cooling = control.cooldownSeconds > 0 && !active;
  const pending = control.pendingDelaySeconds > 0;
  const framePending = pending && control.pendingKind !== "clip";
  const clipPending = pending && control.pendingKind === "clip";
  const delayCooling = cooling && !pending;
  const seconds = String(control.cooldownSeconds);
  const cooldownLabel = t("debug.screenshot.cooldown", { seconds });
  const cooldownHint = vis ? visual("debug.screenshot.cooldown", { seconds }) : cooldownLabel;
  const remaining = String(control.pendingDelaySeconds);
  const delayKey = framePending ? "debug.screenshot.cancelDelay" : "debug.screenshot.delayedIn";
  const delayVars = { seconds: framePending ? remaining : String(control.delaySeconds) };
  const clipKey = active ? "debug.screenshot.clipActive" : clipPending ? "debug.screenshot.clipCancel" : "debug.screenshot.clipIn";
  const clipVars: Record<string, string> = clipPending ? { seconds: remaining }
    : { seconds: String(control.clipSeconds ?? 0), delay: String(control.delaySeconds) };
  const countdown = (shown: boolean) => shown &&
    <span className="lr-debug-screenshot-countdown" aria-hidden="true">{remaining}</span>;
  return <span className="lr-debug-screenshot-actions">
    <span className="lr-debug-screenshot-capture"
      title={cooling ? undefined : vis ? visual("debug.screenshot.action") : t("debug.screenshot.action")}
      tabIndex={cooling ? 0 : undefined} aria-label={cooling ? cooldownLabel : undefined}
      data-cooldown={cooling ? cooldownHint : undefined}>
      <Btn icon="screenshot" size="compact" title="debug.screenshot.action"
        cap={captions ? "debug.screenshot.immediate" : undefined} disabled={cooling || pending || active} onClick={control.onCapture} />
    </span>
    <span className="lr-debug-screenshot-capture"
      title={delayCooling ? undefined : vis ? visual(delayKey, delayVars) : t(delayKey, delayVars)}
      tabIndex={delayCooling ? 0 : undefined} aria-label={delayCooling ? cooldownLabel : undefined}
      data-cooldown={delayCooling ? cooldownHint : undefined}>
      <Btn icon="clock" size="compact" title={delayKey} titleVars={delayVars} pressed={framePending}
        cap={captions ? "debug.screenshot.delayed" : undefined} disabled={delayCooling || clipPending || active}
        iconOverlay={countdown(framePending)} onClick={control.onDelayedCapture} />
    </span>
    {control.onDelayedClip && <span className="lr-debug-screenshot-capture"
      title={delayCooling ? undefined : vis ? visual(clipKey, clipVars) : t(clipKey, clipVars)}
      tabIndex={delayCooling ? 0 : undefined} aria-label={delayCooling ? cooldownLabel : undefined}
      data-cooldown={delayCooling ? cooldownHint : undefined}>
      <Btn icon="record" size="compact" title={clipKey} titleVars={clipVars} pressed={clipPending || active}
        busy={active} cap={captions ? "debug.screenshot.clip" : undefined}
        disabled={delayCooling || framePending || active} iconOverlay={countdown(clipPending)}
        onClick={control.onDelayedClip} />
    </span>}
    {(control.entries.length > 0 || control.noViewers || control.resultsOpen) &&
      <span title={vis ? visualScreenshotCopy["debug.screenshot.results"] : t("debug.screenshot.results")}>
        <Btn icon="eye" size="compact" title="debug.screenshot.results"
          cap={captions ? "debug.screenshot.results" : undefined}
          controls={resultsId} expanded={control.resultsOpen} onClick={control.onToggleResults} />
      </span>}
  </span>;
}

export function DebugScreenshotPopover({ anchor, id, control }: {
  anchor: RefObject<HTMLElement | null>;
  id: string;
  control: DebugScreenshotControl;
}) {
  const { t, vis } = useCopy();
  const panel = useRef<HTMLDivElement>(null);
  const { resultsOpen, entries, noViewers, onToggleResults, onCloseResults, onRedownload } = control;
  const titleKey = control.resultsKind === "clip" ? "debug.screenshot.clipResults" : "debug.screenshot.results";
  const closeKey = control.resultsKind === "clip" ? "debug.screenshot.clipClose" : "debug.screenshot.close";
  useAnchoredPopover(anchor, panel, { side: "above", align: "center", minVisibleHeight: 160 });
  useLayoutEffect(() => {
    const popover = panel.current;
    if (!popover || popover.matches(":popover-open") === resultsOpen) return;
    if (resultsOpen) popover.showPopover();
    else popover.hidePopover();
  }, [resultsOpen]);

  return <div ref={panel} id={id} className="lr-floating-surface lr-playback-menu lr-debug-screenshot-results"
    role="dialog" aria-labelledby={`${id}-title`} popover="auto" onToggle={event => {
      if (event.target !== event.currentTarget) return;
      if (event.newState === "open" && !resultsOpen) onToggleResults();
      if (event.newState === "closed" && resultsOpen) onCloseResults();
    }}>
    <header className="lr-viewer-settings-heading lr-playback-settings-heading">
      <h3 id={`${id}-title`}>
        {vis && <span aria-hidden="true">{visualScreenshotCopy[titleKey]}</span>}
        <span className={vis ? "visually-hidden" : undefined}>{t(titleKey)}</span>
      </h3>
      <Btn icon="x" size="compact" quiet title={closeKey} hint="hint-close" onClick={onCloseResults} />
    </header>
    {entries.length > 0 && <ul className="lr-debug-screenshot-entries">
      {entries.map(entry => {
        const roleKey = ROLE_COPY[entry.role];
        const statusKey = STATUS_COPY[entry.status];
        const statusVars = { percent: String(entry.progress ?? 0) };
        const name = entry.viewerName ?? "";
        const role = t(roleKey, { name }).trim();
        const details = screenshotDetails(entry);
        return <li key={entry.id} className="lr-debug-screenshot-entry">
          <div className="lr-debug-screenshot-entry-info">
            <b className="lr-debug-screenshot-role" title={vis ? name || undefined : role}>
              {vis ? <>
                <span aria-hidden="true">{visualScreenshotCopy[roleKey].replace("{name}", () => name).trim()}</span>
                <span className="visually-hidden">{role}</span>
              </> : role}
            </b>
            {details && <span className="lr-debug-screenshot-details" title={details}>{details}</span>}
            <span className="lr-debug-screenshot-status" data-status={entry.status}>
              {vis && <span aria-hidden="true">{visualScreenshotCopy[statusKey].replace("{percent}", statusVars.percent)}</span>}
              <span className={vis ? "visually-hidden" : undefined}>{t(statusKey, statusVars)}</span>
            </span>
          </div>
          {entry.blob && <span title={vis ? visualScreenshotCopy["debug.screenshot.redownload"] : t("debug.screenshot.redownload")}>
            <Btn icon="refresh" size="dense" quiet title="debug.screenshot.redownload"
              cap="debug.screenshot.redownload" onClick={() => onRedownload(entry.id)} />
          </span>}
        </li>;
      })}
    </ul>}
    {noViewers && <p className="lr-debug-screenshot-empty">
      {vis && <span aria-hidden="true">{visualScreenshotCopy["debug.screenshot.noViewers"]}</span>}
      <span className={vis ? "visually-hidden" : undefined}>{t("debug.screenshot.noViewers")}</span>
    </p>}
  </div>;
}
