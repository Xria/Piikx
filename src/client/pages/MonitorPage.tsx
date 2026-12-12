import { useEffect, useRef, useState } from "react";
import { AppHeader } from "../components/living/Header";
import { Comic } from "../components/living/Comic";
import { LoadingStatus } from "../components/living/WaitingStatus";
import { Btn, SegmentedChoice } from "../components/living/primitives";
import { useCopy } from "../ui/copy";
import { Glyph } from "../ui/icons";
import { navigateTabs } from "../ui/tab-navigation";
import { ranges, type MonitorError, type Snapshot } from "./monitor/api";
import { useMonitor, type QuotaAction } from "./monitor/use-monitor";
import { overallStatus } from "./monitor/status";
import { Deliveries, Status } from "./monitor/StatusMark";
import { stamp } from "./monitor/format";
import { ShareTab } from "./monitor/ShareTab";
import { HealthTab } from "./monitor/HealthTab";
import "./monitor/monitor.css";

function Login({ error, pending, onSubmit }: {
  error?: MonitorError; pending: boolean; onSubmit: (password: string) => void;
}) {
  const { t } = useCopy();
  const [wait, setWait] = useState(0);
  const password = useRef<HTMLInputElement>(null);
  useEffect(() => {
    if (error && !pending) password.current?.focus();
  }, [error, pending]);
  useEffect(() => {
    if (error?.kind !== "wait") return;
    const until = Date.now() + error.seconds * 1000;
    setWait(error.seconds);
    const timer = window.setInterval(() => {
      const left = Math.ceil((until - Date.now()) / 1000);
      setWait(Math.max(0, left));
      if (left <= 0) window.clearInterval(timer);
    }, 1000);
    return () => window.clearInterval(timer);
  }, [error]);

  return <main className="lr-join">
    <form className="lr-join-panel" onSubmit={event => {
      event.preventDefault();
      if (pending || wait > 0) return;
      const form = event.currentTarget;
      onSubmit(String(new FormData(form).get("password")));
      form.reset();
    }}>
      <Comic kind="site-access" theme="paper" />
      <div className="lr-access-text"><h1>{t("monitor.title")}</h1></div>
      <label className="lr-input">
        <Glyph name="key" size={17} />
        <input ref={password} name="password" type="password" autoComplete="current-password" autoFocus required
          enterKeyHint="go" onKeyDown={event => {
            if (event.key !== "Enter" || event.defaultPrevented || event.nativeEvent.isComposing ||
              event.nativeEvent.keyCode === 229) return;
            event.preventDefault();
            if (!event.repeat && !pending && !wait) event.currentTarget.form?.requestSubmit();
          }}
          disabled={pending} aria-label={t("monitor.password")} placeholder={t("monitor.password")} />
      </label>
      {wait > 0 ? <Status state="warn" label={t("monitor.wait", { seconds: String(wait) })} />
        : error && error.kind !== "wait" && <div role="alert">
          <Status state="fail" label={t(error.kind === "wrong" ? "monitor.wrong" : "monitor.requestFailed")} />
        </div>}
      <Btn icon="arrowRight" title="monitor.login" cap="monitor.login" tone="primary" type="submit"
        disabled={pending || wait > 0} busy={pending} />
    </form>
  </main>;
}

const tabs = ["share", "health"] as const;
type Tab = typeof tabs[number];

function Dashboard({ data, quota }: { data: Snapshot; quota: QuotaAction }) {
  const { t } = useCopy();
  const [tab, setTab] = useState<Tab>(() => new URLSearchParams(location.search).get("tab") === "health" ? "health" : "share");
  function select(value: Tab) {
    const url = new URL(location.href);
    url.searchParams.set("tab", value);
    history.replaceState(history.state, "", url);
    setTab(value);
  }
  const overall = overallStatus(data.health, data.overview.selfCheck);
  const causes = overall.causes.map(cause => typeof cause === "string" ? t(cause)
    : t("monitor.probeStale", { probe: t(`monitor.${cause.stale}`) }));
  return <>
    <div className="mon-row mon-panel mon-overall" role="status">
      {t("monitor.overall")}
      <span><Status state={overall.state} />{causes.length > 0 && ` · ${causes.join(" · ")}`}</span>
    </div>
    <div className="lr-toggle mon-tabs" role="tablist" aria-label={t("monitor.title")} onKeyDown={navigateTabs}>
      {tabs.map(value => <button type="button" key={value} role="tab" id={value + "-tab"}
        aria-selected={tab === value} aria-controls={value} tabIndex={tab === value ? 0 : -1}
        className={tab === value ? "is-selected" : undefined} onClick={() => select(value)}>
        <Glyph name={value === "share" ? "tv" : "server"} size={18} />{t(`monitor.${value}`)}
      </button>)}
    </div>
    <section id="share" role="tabpanel" aria-labelledby="share-tab" tabIndex={0} hidden={tab !== "share"}>
      {tab === "share" && <ShareTab {...data} quota={quota} />}
    </section>
    <section id="health" role="tabpanel" aria-labelledby="health-tab" tabIndex={0} hidden={tab !== "health"}>
      {tab === "health" && <HealthTab health={data.health} series={data.series} />}
    </section>
  </>;
}

export function MonitorPage() {
  const { t } = useCopy();
  const { access, range, data, failed, error, pending, results, run, selectRange, refresh, quota } = useMonitor();
  return <div className="lr-app">
    <title>{t("monitor.title")} · Piik</title>
    <AppHeader />
    {access === "disabled" ? <main className="lr-join">
      <div className="lr-join-panel">
        <Comic kind="warning" theme="paper" tone="off" />
        <h1 className="lr-access-text">{t("monitor.disabled")}</h1>
      </div>
    </main> : access === "login" ? <Login error={error} pending={pending === "login"} onSubmit={password => void run("login", password)} />
      : <main className="monitor">
        <div className="mon-row mon-toolbar">
          <div>
            <h1>{t("monitor.title")}</h1>
            {data && <time>{t("monitor.updated", { time: stamp(data.overview.endMs, "time") })}</time>}
          </div>
          <SegmentedChoice label={t("monitor.range")} value={range} onChange={selectRange}
            options={ranges.map(value => ({ value, label: t(`monitor.${value}`) }))} />
          <div className="mon-row">
            <Btn icon="send" size="compact" title="monitor.test" cap="monitor.test"
              busy={pending === "test"} disabled={!!pending || !data} onClick={() => void run("test")} />
            <Btn icon="door" size="compact" quiet title="monitor.logout" cap="monitor.logout"
              busy={pending === "logout"} disabled={pending === "logout" || pending === "quota"} onClick={() => void run("logout")} />
          </div>
        </div>
        {error && <div role="alert"><Status state="fail" label={t("monitor.requestFailed")} /></div>}
        {results && <div className="mon-panel mon-row" role="status">
          <h2>{t("monitor.test")}</h2>
          <Deliveries targets={results.map(result => ({ target: result.target, lastDelivery: result }))} />
        </div>}
        {failed && <div className="mon-row" role="alert">
          <Status state="warn" label={t("monitor.unavailable")} />
          <Btn icon="refresh" size="dense" title="common.retry" cap="common.retry" onClick={refresh} />
        </div>}
        {data ? <Dashboard data={data} quota={quota} /> : !failed && <LoadingStatus label="common.loading" />}
      </main>}
  </div>;
}
