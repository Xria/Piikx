import type { Lang } from "../ui/copy";

export type GuideAnchors = { en: string; zh: string };

/** Help opens the repository guide directly; Piik never probes the project website. */
export function guideLink(lang: Lang, article: string, anchors?: GuideAnchors): string {
  const chinese = lang === "zh" || lang === "zh-Hant";
  const fragment = anchors ? `#${chinese ? anchors.zh : anchors.en}` : "";
  return `https://github.com/TNTcraftHIM/Piik/blob/main/docs/guide/${article}${chinese ? ".zh-CN" : ""}.md${fragment}`;
}
