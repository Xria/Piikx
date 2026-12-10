// Build identity for version labels and the notice that the Site serves a newer Web build.
import { useSyncExternalStore } from "react";
import { z } from "zod";
import { sitePath } from "./site-path";

const revisionPattern = /^[a-f0-9]{40}$/i;
const releasePattern = /^v\d+\.\d+\.\d+$/;
const SITE_BUILD_CHECK_MS = 60_000;

/** The Web build running on this page, as injected by the packagers. */
export const webBuild = {
  version: import.meta.env.VITE_PIIK_VERSION || "development",
  revision: import.meta.env.VITE_PIIK_REVISION ?? "",
};

export const isReleaseVersion = (version: string) => releasePattern.test(version);

/** Releases show their tag; other builds add the short source revision. */
export function formatBuildVersion(version: string, revision = ""): string {
  return !isReleaseVersion(version) && revisionPattern.test(revision)
    ? `${version} (${revision.slice(0, 7).toLowerCase()})` : version;
}

// The Vite build writes the same identity to piik-build.json beside index.html.
const siteBuildSchema = z.object({
  version: z.string().regex(/^(?:development|v\d+\.\d+\.\d+(?:\.[1-9]\d*)?)$/),
  revision: z.string().regex(revisionPattern),
});
export type SiteBuild = z.infer<typeof siteBuildSchema>;

let siteBuild: SiteBuild | null = null;
const listeners = new Set<() => void>();
let stopChecks: (() => void) | undefined;

function publish(next: SiteBuild | null) {
  if (next?.revision === siteBuild?.revision) return;
  siteBuild = next;
  for (const listener of listeners) listener();
}

function startChecks(): () => void {
  let timer: number | undefined;
  let request: AbortController | undefined;
  const check = async () => {
    request?.abort();
    const current = request = new AbortController();
    try {
      const response = await fetch(sitePath("/piik-build.json"), {
        cache: "no-store", headers: { Accept: "application/json" }, signal: current.signal,
      });
      const parsed = response.ok ? siteBuildSchema.safeParse(await response.json()) : null;
      if (parsed?.success && request === current) {
        publish(parsed.data.revision.toLowerCase() === webBuild.revision.toLowerCase() ? null : parsed.data);
      }
    } catch {
      // A restarting or unreachable Site is checked again on the next round.
    }
  };
  // Hidden pages stop checking and check again as soon as they are shown.
  const schedule = () => {
    window.clearInterval(timer);
    timer = undefined;
    if (document.visibilityState !== "visible") return;
    void check();
    timer = window.setInterval(() => void check(), SITE_BUILD_CHECK_MS);
  };
  document.addEventListener("visibilitychange", schedule);
  schedule();
  return () => {
    document.removeEventListener("visibilitychange", schedule);
    window.clearInterval(timer);
    request?.abort();
  };
}

/** Checks the Site's Web build while at least one listener watches it. */
export function watchSiteBuild(listener: () => void): () => void {
  listeners.add(listener);
  // Development pages have no packaged identity to compare.
  if (listeners.size === 1 && revisionPattern.test(webBuild.revision)) stopChecks = startChecks();
  return () => {
    listeners.delete(listener);
    if (listeners.size > 0) return;
    stopChecks?.();
    stopChecks = undefined;
  };
}

/** The Site's Web build while it differs from the one running on this page. */
export const siteBuildUpdate = (): SiteBuild | null => siteBuild;

export function useSiteBuildUpdate(): SiteBuild | null {
  return useSyncExternalStore(watchSiteBuild, siteBuildUpdate, () => null);
}
