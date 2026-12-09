import { afterEach, describe, expect, it, vi } from "vitest";
import { siteBasePath, siteIdentity, siteIdentityFrom, sitePath, siteRoutePath } from "../src/client/lib/site-path";

function serveBelow(base: string | null): void {
  const origin = "https://share.example";
  vi.stubGlobal("document", { querySelector: () => base === null ? null : { href: new URL(base, origin).href } });
  vi.stubGlobal("window", { location: { origin } });
}

afterEach(() => vi.unstubAllGlobals());

describe("Site path", () => {
  it("maps Site paths and routes below the server-written base", () => {
    serveBelow("/piik/");
    expect(siteBasePath()).toBe("/piik/");
    expect(sitePath("/api/rooms")).toBe("/piik/api/rooms");
    expect(sitePath("/")).toBe("/piik/");
    expect(siteRoutePath("/piik/r/1234")).toBe("/r/1234");
    expect(siteRoutePath("/piik/")).toBe("/");
    expect(siteIdentity()).toBe("https://share.example/piik/");
  });

  it("keeps root Sites and pages without a base unchanged", () => {
    for (const base of ["/", null]) {
      serveBelow(base);
      expect(sitePath("/api/rooms")).toBe("/api/rooms");
      expect(siteRoutePath("/r/1234")).toBe("/r/1234");
      expect(siteIdentity()).toBe("https://share.example");
    }
  });

  it("reads a typed Site path and drops a trailing invitation or entry page", () => {
    expect(siteIdentityFrom("198.51.100.42/piik")).toBe("https://198.51.100.42/piik/");
    expect(siteIdentityFrom("https://share.example/piik/r/1234?lang=en#v=private")).toBe("https://share.example/piik/");
    expect(siteIdentityFrom("https://share.example/a/b/join")).toBe("https://share.example/a/b/");
    expect(siteIdentityFrom("https://share.example/r/1234#v=private")).toBe("https://share.example");
  });
});
