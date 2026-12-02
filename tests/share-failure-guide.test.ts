import { describe, expect, it } from "vitest";
import { shareFailureGuideSection } from "../src/client/components/living/ShareFailureHelp";
import { guideLink } from "../src/client/lib/guide-link";
import { hostFailureChecks } from "../src/client/pages/host-page-notices";
import { pages } from "../site/docs/pages.mjs";

describe("sharing failure help", () => {
  it.each([
    ["browser/NotAllowedError", "no-screen-picker"],
    ["browser/NotReadableError", "sharing-does-not-start-after-source-selection"],
    ["app/start-share/disconnected", "app-windows-or-screens-are-missing"],
    ["site/http-403", "room-creation-returns-403"],
    ["site/http-500", undefined],
  ])("uses the relevant troubleshooting section for %s", (code, section) => {
    const anchors = shareFailureGuideSection(code, hostFailureChecks(code));
    expect(anchors?.en).toBe(section);
    const link = new URL(guideLink("zh", "troubleshooting", anchors));
    const page = pages.find(page => page.source === link.pathname.split("/blob/main/")[1]);
    expect(page, link.href).toBeDefined();
    if (section) expect(page!.anchors.get(decodeURIComponent(link.hash.slice(1))), link.href).toBe(section);
    else expect(link.hash).toBe("");
  });

  it("uses the Chinese article and section for Traditional Chinese", () => {
    const code = "site/http-403";
    const anchors = shareFailureGuideSection(code, hostFailureChecks(code));
    expect(guideLink("zh-Hant", "troubleshooting", anchors))
      .toBe("https://github.com/TNTcraftHIM/Piik/blob/main/docs/guide/troubleshooting.zh-CN.md#创建房间返回-403");
  });
});
