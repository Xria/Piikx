import { useCallback, useState, useSyncExternalStore } from "react";
import {
  DebugReportManualError,
  type DebugReportManualFailure,
  type DebugReportReceipt,
  type DebugReportUploadControl,
} from "../../lib/debug-report-upload";
import { browserDebugEnabled, withBrowserDebug } from "../../lib/debug";
import { visualDebugReportCopy } from "../../locales/visual";
import { useCopy, type CopyKey } from "../../ui/copy";
import { Btn } from "./primitives";
import { Tooltip } from "./Tooltip";

type ReportCopyKey = keyof typeof visualDebugReportCopy;
type UploadPhase = "idle" | "requesting" | "uploading" | "saved" | "failed";

const UNSUBSCRIBE_NONE = () => () => {};

const FAILURE_COPY: Record<DebugReportManualFailure, ReportCopyKey> = {
  unavailable: "debug.reportUpload.unavailable",
  timeout: "debug.reportUpload.timeout",
  "upload-failed": "debug.reportUpload.failed",
  cooldown: "debug.reportUpload.cooldown",
};

/**
 * Role-agnostic manual debug-report upload. The page supplies the uploader
 * control; this button owns only its presentation and the diagnostics opt-in.
 */
export function DebugReportUploadButton({ control }: { control: DebugReportUploadControl | null }) {
  const { t, vis } = useCopy();
  const [phase, setPhase] = useState<UploadPhase>("idle");
  const [receipt, setReceipt] = useState<DebugReportReceipt | null>(null);
  const [failure, setFailure] = useState<DebugReportManualFailure | null>(null);
  const subscribe = useCallback(
    (listener: () => void) => control?.subscribe(listener) ?? UNSUBSCRIBE_NONE(),
    [control],
  );
  const readCooldown = useCallback(() => control?.manualCooldownSeconds() ?? 0, [control]);
  const cooldownSeconds = useSyncExternalStore(subscribe, readCooldown, readCooldown);
  const busy = phase === "requesting" || phase === "uploading";
  const cooling = cooldownSeconds > 0 && !busy;

  const statusKey: ReportCopyKey | null = phase === "requesting"
    ? "debug.reportUpload.requesting"
    : phase === "uploading"
      ? "debug.reportUpload.uploading"
      : phase === "saved"
        ? "debug.reportUpload.saved"
        : phase === "failed" && failure !== null
          ? FAILURE_COPY[failure]
          : null;
  const title: CopyKey = !browserDebugEnabled
    ? "debug.start"
    : cooling
      ? "debug.reportUpload.cooldown"
      : phase === "failed" ? "debug.reportUpload.retry" : "debug.reportUpload.action";
  const titleVars = cooling ? { seconds: String(cooldownSeconds) } : undefined;
  const hint: CopyKey = !browserDebugEnabled
    ? "debug.startHint"
    : statusKey ?? (cooling ? "debug.reportUpload.cooldown" : "debug.reportUpload.hint");
  const hintVars = cooling ? { seconds: String(cooldownSeconds) } : undefined;
  const hintKind = !browserDebugEnabled
    ? "debug-start"
    : phase === "failed" ? "debug-export-failed" : "hint-debug-export";

  // Visual mode expresses the same state with glyphs; the localized sentence
  // stays in the accessibility tree.
  function copy(key: ReportCopyKey, vars?: Record<string, string>) {
    const text = t(key, vars);
    if (!vis) return text;
    let visual: string = visualDebugReportCopy[key];
    for (const [name, value] of Object.entries(vars ?? {})) {
      visual = visual.replace(`{${name}}`, () => value);
    }
    return <>
      <span aria-hidden="true">{visual}</span>
      <span className="visually-hidden">{text}</span>
    </>;
  }

  function startDiagnostics(): void {
    // Manual upload reads the same retained history as export, so it must
    // begin collection through the explicit opt-in reload, never silently.
    if (!window.confirm(t("debug.startConfirm"))) return;
    window.location.assign(withBrowserDebug(window.location.href, true));
  }

  function onClick(): void {
    if (!browserDebugEnabled) {
      startDiagnostics();
      return;
    }
    if (busy) return;
    if (!control) {
      setFailure("unavailable");
      setPhase("failed");
      return;
    }
    setReceipt(null);
    setFailure(null);
    setPhase("requesting");
    void control.requestManual(() => setPhase("uploading")).then((next) => {
      setReceipt(next);
      setPhase("saved");
    }, (error: unknown) => {
      if (error instanceof DebugReportManualError && error.reason === "cooldown") {
        setFailure(null);
        setPhase("idle");
        return;
      }
      setFailure(error instanceof DebugReportManualError ? error.reason : "upload-failed");
      setPhase("failed");
    });
  }

  const button = (
    <Btn
      size="compact"
      quiet
      icon={!browserDebugEnabled ? "cpu" : phase === "saved" ? "check" : phase === "failed" ? "alert" : "arrowUp"}
      title={title}
      titleVars={titleVars}
      cap={!browserDebugEnabled ? "debug.start" : cooling || busy ? undefined : "debug.reportUpload.action"}
      busy={busy}
      disabled={cooling || busy}
      iconOverlay={cooling ? <span className={vis ? "lr-viewer-report-countdown" : "lr-cap"} aria-hidden="true">
        {vis ? visualDebugReportCopy["debug.reportUpload.cooldown"].replace("{seconds}", String(cooldownSeconds))
          : t("debug.reportUpload.cooldown", { seconds: String(cooldownSeconds) })}
      </span> : undefined}
      onClick={onClick}
    />
  );

  return <>
    <Tooltip
      kind={hintKind}
      tone={phase === "failed" ? "bad" : phase === "saved" ? "live" : busy ? "busy" : "off"}
      motion={busy ? "progress" : phase === "failed" ? "still" : "demo"}
      text={vis ? undefined : t(hint, hintVars)}
      place="below"
      align="end"
    >
      {button}
    </Tooltip>
    {statusKey !== null && <span
      className="lr-viewer-report-status"
      data-status={phase === "saved" ? "saved" : phase === "failed" ? failure ?? "failed" : "waiting"}
      role="status"
      aria-live="polite"
    >
      {copy(statusKey)}
      {phase === "saved" && receipt !== null && receipt.filename !== ""
        ? <> <span className="lr-viewer-report-filename">{receipt.filename}</span></>
        : null}
    </span>}
  </>;
}
