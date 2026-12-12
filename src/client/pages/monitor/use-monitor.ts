import { useEffect, useRef, useState } from "react";
import { authenticate, loadMonitor, MonitorError, testAlert, type Delivery, type Range, type Snapshot } from "./api";

type Access = "active" | "login" | "disabled";
type Action = "login" | "logout" | "test";

export function useMonitor() {
  const [access, setAccess] = useState<Access>("active");
  const [range, setRange] = useState<Range>("24h");
  const [data, setData] = useState<Snapshot>();
  const [failed, setFailed] = useState(false);
  const [revision, setRevision] = useState(0);
  const [pending, setPending] = useState<Action>();
  const [error, setError] = useState<MonitorError>();
  const [results, setResults] = useState<Delivery[]>();
  const action = useRef<AbortController | null>(null);

  function changeAccess(next: Access) {
    action.current?.abort();
    action.current = null;
    setPending(undefined);
    setResults(undefined);
    setError(undefined);
    setData(undefined);
    setFailed(false);
    setAccess(next);
  }

  function accessLost(error: unknown) {
    if (!(error instanceof MonitorError) || (error.kind !== "login" && error.kind !== "disabled")) return false;
    changeAccess(error.kind);
    return true;
  }

  function refresh() {
    setRevision(value => value + 1);
  }

  useEffect(() => () => action.current?.abort(), []);

  useEffect(() => {
    if (access !== "active" || pending === "logout") return;
    let request: AbortController | undefined;
    let timer: number | undefined;
    function stop() {
      window.clearInterval(timer);
      request?.abort();
    }
    async function read() {
      if (request && !request.signal.aborted) return;
      const controller = new AbortController();
      request = controller;
      try {
        const next = await loadMonitor(range, controller.signal);
        if (controller.signal.aborted) return;
        setData(next);
        setFailed(false);
      } catch (error) {
        if (!controller.signal.aborted && !accessLost(error)) setFailed(true);
      } finally {
        if (request === controller) request = undefined;
      }
    }
    function visibility() {
      stop();
      if (!document.hidden) {
        void read();
        timer = window.setInterval(read, 30_000);
      }
    }
    visibility();
    document.addEventListener("visibilitychange", visibility);
    return () => {
      stop();
      document.removeEventListener("visibilitychange", visibility);
    };
  }, [access, range, revision, pending === "logout"]);

  async function run(kind: Action, password = "") {
    action.current?.abort();
    const controller = new AbortController();
    action.current = controller;
    const { signal } = controller;
    setPending(kind);
    setError(undefined);
    if (kind === "test") setResults(undefined);
    try {
      if (kind === "test") {
        const response = await testAlert(signal);
        if (signal.aborted) return;
        setResults(response.results);
        refresh();
      } else {
        const response = await authenticate(kind === "login" ? password : null, signal);
        if (!signal.aborted) changeAccess(response.authenticated ? "active" : "login");
      }
    } catch (error) {
      if (!signal.aborted && !accessLost(error)) {
        setError(error instanceof MonitorError ? error : new MonitorError("unavailable"));
      }
    } finally {
      if (!signal.aborted) {
        action.current = null;
        setPending(undefined);
      }
    }
  }

  return { access, range, data, failed, error, pending, results, run, refresh,
    selectRange(next: Range) {
      setData(undefined);
      setFailed(false);
      setRange(next);
    },
  };
}
