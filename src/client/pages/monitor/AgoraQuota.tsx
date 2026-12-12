import { useState } from "react";
import { Btn } from "../../components/living/primitives";
import { budgetStandardMinutes, formatMinutes, remainingStandardMinutes } from "../../lib/agora-usage";
import { useCopy } from "../../ui/copy";
import type { AgoraUsage } from "./api";
import { parseRemainingMinutes } from "./sharing";
import { Status } from "./StatusMark";
import type { QuotaAction } from "./use-monitor";

export function AgoraQuota({ usage, action }: { usage: AgoraUsage; action: QuotaAction }) {
  const { t } = useCopy();
  const [draft, setDraft] = useState<string | null>(null);
  const [result, setResult] = useState<"saved" | "failed">();
  const { month, budgetSeconds, usedSeconds, exhausted, unavailable } = usage;
  const budget = budgetStandardMinutes(budgetSeconds);
  const used = (usedSeconds / 60).toLocaleString("en-US", { maximumFractionDigits: 2 });
  const remaining = remainingStandardMinutes(usedSeconds, budgetSeconds);
  const minutes = parseRemainingMinutes(draft ?? "", budget);
  const invalid = !!draft && minutes === null;
  const saving = action.pending === "quota";

  return <section className="mon-quota mon-stack">
    <div className="mon-row">
      <h2>{t("monitor.usage")}</h2>
      {unavailable ? <Status state="warn" label={t("monitor.unmetered")} /> : <>
        <span>{t("monitor.minutes", { used, budget: formatMinutes(budget) })}</span>
        {exhausted ? <Status state="warn" label={t("monitor.exhausted")} />
          : <strong>{t("monitor.remaining", { n: formatMinutes(remaining) })}</strong>}
        {result === "saved" && <span role="status"><Status state="ok" label={t("monitor.quotaSaved")} /></span>}
        <Btn icon="pencil" title="monitor.correctQuota" cap="monitor.correctQuota" size="dense"
          expanded={draft !== null} disabled={saving} onClick={() => {
            setDraft(draft === null ? "" : null);
            setResult(undefined);
          }} />
      </>}
    </div>
    {!unavailable && draft !== null && <form className="mon-stack" onSubmit={async event => {
      event.preventDefault();
      if (minutes === null || action.pending) return;
      setResult(undefined);
      const saved = await action.save(month, minutes);
      if (saved) setDraft(null);
      setResult(saved ? "saved" : "failed");
    }}>
      <p className="mon-meta" id="quota-help">
        <a href="https://console.shengwang.cn/overview" target="_blank" rel="noreferrer">{t("monitor.console")}</a>
        {" "}{t("monitor.quotaHelp", { month })}
      </p>
      <div className="mon-row">
        <label className="lr-input">{t("monitor.quotaLabel")}
          <input inputMode="numeric" autoComplete="off" required autoFocus value={draft} disabled={saving}
            aria-invalid={invalid} aria-describedby="quota-help quota-preview"
            placeholder={`0 – ${formatMinutes(budget)}`} onChange={event => {
              setDraft(event.target.value);
              setResult(undefined);
            }} />
        </label>
        <Btn icon="save" title="monitor.saveQuota" cap="monitor.saveQuota" size="compact" type="submit"
          tone={minutes === 0 ? "danger" : "primary"} disabled={!!action.pending || minutes === null} busy={saving} />
        <Btn icon="x" title="common.cancel" cap="common.cancel" size="compact" quiet disabled={saving} onClick={() => setDraft(null)} />
      </div>
      <div id="quota-preview" role="status" className="mon-meta">
        {invalid ? <Status state="fail" label={t("monitor.quotaInvalid", { budget: formatMinutes(budget) })} />
          : minutes === 0 ? <Status state="warn" label={t("monitor.quotaZero")} />
          : minutes !== null && t("monitor.quotaPreview", { used: formatMinutes(budget - minutes), remaining: formatMinutes(minutes) })}
      </div>
      {result === "failed" && <div role="alert"><Status state="fail" label={t("monitor.quotaFailed")} /></div>}
    </form>}
  </section>;
}
