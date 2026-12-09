// The Site may be served below a path such as /piik/. The server writes that
// path into index.html's <base>; everything here derives from it.

/** The path the Site is served under: "/" or "/piik/". */
export function siteBasePath(): string {
  // Test doubles and workers may provide a partial document or none.
  const base = typeof document === "undefined" ? null : document.querySelector?.("base");
  return base ? new URL(base.href).pathname : "/";
}

/** Maps a root-relative Site path such as "/api/rooms" below the Site path. */
export function sitePath(path: string): string {
  return siteBasePath() + path.replace(/^\//, "");
}

/** Returns a pathname relative to the Site path, "/" rooted, for route parsing. */
export function siteRoutePath(pathname: string): string {
  const base = siteBasePath();
  return pathname.startsWith(base) ? "/" + pathname.slice(base.length) : pathname;
}

/** The Site's identity for the App: its origin, plus its path when not at the root. */
export function siteIdentity(): string {
  const base = siteBasePath();
  return window.location.origin + (base === "/" ? "" : base);
}

// The App's NormalizeSite accepts the same plain segments.
const SITE_SEGMENT = /^[A-Za-z0-9_~-][A-Za-z0-9._~-]*$/;
const APP_ROUTE = /(?:^|\/)(?:r\/[^/]*|r|join|client)\/?$/;

/**
 * Reads a typed or pasted address as a Site identity (see siteIdentity). An
 * invitation or join path at the end names a page of the Site, not its path.
 * Permission still belongs to the origin; the path only says where to open it.
 */
export function siteIdentityFrom(address: string): string | null {
  try {
    const value = address.trim();
    const url = new URL(value.includes("://") ? value : `https://${value}`);
    if (!["http:", "https:"].includes(url.protocol) || url.username || url.password ||
        /\s/.test(decodeURIComponent(url.hostname))) return null;
    const segments = url.pathname.replace(APP_ROUTE, "").split("/").filter(Boolean);
    // Any other page address still names the Site at its origin.
    const path = segments.length && segments.every(segment => SITE_SEGMENT.test(segment)) ? `/${segments.join("/")}/` : "";
    return url.origin + path;
  } catch { return null; }
}
