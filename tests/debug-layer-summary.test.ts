import { execFileSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { expect, it } from "vitest";

it("summarizes Agora gateway capabilities once per sender without adding timeline or CSV columns", () => {
  const root = mkdtempSync(join(tmpdir(), "piik-debug-layer-"));
  try {
    const report = join(root, "browser.json"), csv = join(root, "summary.csv");
    const sender = {
      at: "2026-12-06T12:00:00Z", scope: "agora", event: "sender",
      details: { connectionId: "current", h264Profile: "640033" },
    };
    writeFileSync(report, JSON.stringify({ events: [
      { ...sender, details: { ...sender.details, serverH264Profiles: ["42001f"], serverVideoFeedbacks: ["goog-remb"] } },
      { ...sender, details: {
        ...sender.details, serverH264Profiles: ["42001f", "640032"], serverVideoFeedbacks: ["goog-remb", "nack pli"],
      } },
      { ...sender, details: { ...sender.details, connectionId: "legacy" } },
    ] }));
    const script = fileURLToPath(new URL("../scripts/debug-layer-summary.mjs", import.meta.url));
    const stdout = execFileSync(process.execPath, [script, "--timeline", "--csv", csv, report], { encoding: "utf8" });
    const [timeline, summary] = stdout.split("==== Summary");
    expect(timeline).not.toMatch(/serverH264Profiles|serverVideoFeedbacks/);
    expect(summary).toMatch(/agora:current +samples=2 +h264Pref=640033 +serverH264Profiles=42001f,640032 +serverVideoFeedbacks=goog-remb,nack pli/);
    expect(summary).toMatch(/agora:legacy +samples=1 +h264Pref=640033\r?\n/);
    expect(readFileSync(csv, "utf8").split("\n")[0]).toBe(
      "time,source,layer,stream,capKbps,captureFps,h264Pref,requestKbps,sdkSendFps,sdkSendKbps,sdkTargetKbps,serverKbps",
    );
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});
