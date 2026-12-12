import { Glyph } from "../../ui/icons";
import { useCopy } from "../../ui/copy";
import type { Delivery } from "./api";
import { stamp } from "./format";

const marks = { ok: "check", warn: "alert", fail: "x", waiting: "clock" } as const;

export function Status({ state, label }: { state: keyof typeof marks; label?: string }) {
  const { t } = useCopy();
  return <span className="mon-status" data-state={state}>
    <Glyph name={marks[state]} size={17} />{label ?? t(`monitor.${state}`)}
  </span>;
}

export function Deliveries({ targets }: { targets: { target: string; lastDelivery: Delivery | null }[] }) {
  const { t } = useCopy();
  if (!targets.length) return <span>{t("monitor.noTargets")}</span>;
  return <ul className="mon-list">{targets.map(({ target, lastDelivery: result }) =>
    <li key={target} className="mon-row">
      <strong>{target}</strong>
      {result ? <>
        {result.status === "ok"
          ? <Status state="ok" label={t("monitor.delivered")} />
          : <Status state="fail" label={t("monitor.failed")} />}
        <span>{result.latencyMs} ms</span>
        <time>{stamp(result.timestampMs)}</time>
      </> : t("monitor.noDelivery")}
    </li>)}</ul>;
}
