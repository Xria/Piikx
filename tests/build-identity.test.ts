import { afterEach, describe, expect, it, vi } from "vitest";

const own = "a".repeat(40);
const next = "b".repeat(40);

async function load(revision: string) {
  vi.resetModules();
  vi.stubEnv("VITE_PIIK_VERSION", "v2.9.0.146");
  vi.stubEnv("VITE_PIIK_REVISION", revision);
  const document = Object.assign(new EventTarget(), { visibilityState: "visible" });
  vi.stubGlobal("document", document);
  vi.stubGlobal("window", globalThis);
  let served: unknown = { version: "v2.9.0.146", revision: own };
  const fetch = vi.fn(async (_path: string, _init: RequestInit) => {
    if (served instanceof Error) throw served;
    return { ok: true, json: async () => served };
  });
  vi.stubGlobal("fetch", fetch);
  const identity = await import("../src/client/lib/build-identity");
  return {
    ...identity, fetch,
    serve(value: unknown) { served = value; },
    show(visible: boolean) {
      document.visibilityState = visible ? "visible" : "hidden";
      document.dispatchEvent(new Event("visibilitychange"));
    },
  };
}

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllEnvs();
  vi.unstubAllGlobals();
});

describe("build identity", () => {
  it("labels releases by tag and other builds with their source revision", async () => {
    const { formatBuildVersion } = await load(own);
    expect(formatBuildVersion("v2.9.0", own)).toBe("v2.9.0");
    expect(formatBuildVersion("v2.9.0.146", own)).toBe("v2.9.0.146 (aaaaaaa)");
    expect(formatBuildVersion("development", own)).toBe("development (aaaaaaa)");
    expect(formatBuildVersion("v2.9.0.146")).toBe("v2.9.0.146");
  });

  it("offers the Site's newer Web build only while the page is visible", async () => {
    vi.useFakeTimers();
    const page = await load(own);
    const changed = vi.fn();
    const stop = page.watchSiteBuild(changed);
    await vi.advanceTimersByTimeAsync(0);
    expect(page.fetch).toHaveBeenCalledTimes(1);
    expect(page.fetch.mock.calls[0]).toEqual(["/piik-build.json", expect.objectContaining({ cache: "no-store" })]);
    expect(page.siteBuildUpdate()).toBeNull();

    // A restarting Site keeps the current answer until the next round.
    page.serve(new Error("restarting"));
    await vi.advanceTimersByTimeAsync(60_000);
    page.serve({ version: "v2.9.0.147", revision: next });
    await vi.advanceTimersByTimeAsync(60_000);
    expect(page.siteBuildUpdate()).toEqual({ version: "v2.9.0.147", revision: next });
    expect(changed).toHaveBeenCalledTimes(1);

    page.show(false);
    const checks = page.fetch.mock.calls.length;
    await vi.advanceTimersByTimeAsync(180_000);
    expect(page.fetch).toHaveBeenCalledTimes(checks);
    page.serve({ version: "v2.9.0.146", revision: own });
    page.show(true);
    await vi.advanceTimersByTimeAsync(0);
    expect(page.siteBuildUpdate()).toBeNull();

    stop();
    await vi.advanceTimersByTimeAsync(180_000);
    expect(page.fetch).toHaveBeenCalledTimes(checks + 1);
  });

  it("does not check from an unpackaged development page", async () => {
    vi.useFakeTimers();
    const page = await load("");
    const stop = page.watchSiteBuild(() => {});
    await vi.advanceTimersByTimeAsync(120_000);
    expect(page.fetch).not.toHaveBeenCalled();
    stop();
  });
});
