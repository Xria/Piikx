import { createHash } from "node:crypto";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { expect, it, vi } from "vitest";

const source = vi.hoisted(() => ({
  revision: "a".repeat(40), workspace: "", output: "", scenario: "", assembled: false,
  agoraPath: "", probedAgora: false,
}));

vi.mock("node:child_process", async (original) => ({
  ...await original<typeof import("node:child_process")>(),
  execFileSync: (_command: string, args: string[]) => {
    if (args[0] === "rev-parse") return source.revision;
    if (args[0] === "status") return source.scenario === "dirty" ? " M native/capture/windows/main.cpp\n" : "";
    throw new Error(`Unexpected Git observation: ${args.join(" ")}`);
  },
  spawnSync: (_command: string, args: string[]) => {
    if (source.scenario === "bad-agora-probe") {
      if (_command.endsWith("piik-agora-publish.exe") && args[0] === "--probe") {
        source.probedAgora = true;
        return { status: 0, stdout: '{"protocol":2,"helper":"piik-agora-publish"}', stderr: "" };
      }
      if (args[0] === "--help" || args[0] === "--version") {
        return { status: 0, stdout: "", stderr: "" };
      }
    }
    if (!args[0]?.endsWith("assemble-app.mjs")) throw new Error(`Unexpected command: ${args.join(" ")}`);
    if (args.includes("--agora")) source.agoraPath = args[args.indexOf("--agora") + 1]!;
    mkdirSync(args[2]!);
    source.assembled = true;
    if (source.scenario === "output-created") {
      mkdirSync(source.output);
      writeFileSync(join(source.output, "user.txt"), "keep");
    }
    return { status: 0, stdout: "", stderr: "" };
  },
}));
vi.mock("../scripts/app-package-targets.mjs", async (original) => ({
  ...await original<typeof import("../scripts/app-package-targets.mjs")>(),
  CLOUDFLARED_VERSION: "fixture",
  appPackageTarget: () => ({
    id: "fixture", nodePlatform: process.platform, nodeArch: process.arch,
    goos: source.scenario === "bad-agora-probe" ? "windows" : undefined, appName: "piik-app.exe",
    captureName: null, tunnelName: "fixture-tunnel", tunnelAsset: "fixture-tunnel",
    tunnelSha256: createHash("sha256").update("fixture tunnel").digest("hex"),
  }),
}));
vi.mock("../scripts/build-workspace.mjs", async (original) => ({
  ...await original<typeof import("../scripts/build-workspace.mjs")>(),
  resetBuildWorkspace: () => { mkdirSync(source.workspace); return source.workspace; },
}));
vi.mock("../scripts/archive-tool.mjs", () => ({
  createZip: (_root: string, archive: string) => {
    writeFileSync(archive, "incomplete archive");
    if (source.scenario !== "bad-agora-probe") throw new Error("archive interrupted");
  },
  extractZip: (_archive: string, root: string) => {
    if (source.scenario !== "bad-agora-probe") throw new Error("incomplete archive must not be extracted");
    const { requiredDlls } = JSON.parse(readFileSync(new URL(
      "../native/agora/windows/agora-dependencies.json", import.meta.url,
    ), "utf8"));
    mkdirSync(join(root, "runtime", "tunnel"), { recursive: true });
    mkdirSync(join(root, "runtime", "agora"), { recursive: true });
    writeFileSync(join(root, "REVISION"), `${source.revision}\n`);
    for (const file of ["LICENSE", "THIRD-PARTY-NOTICES.txt", "runtime/tunnel/THIRD-PARTY-NOTICES.txt",
      "runtime/agora/THIRD-PARTY-NOTICES.txt", "runtime/agora/piik-agora-publish.exe"]) {
      writeFileSync(join(root, file), "fixture");
    }
    for (const file of requiredDlls) writeFileSync(join(root, "runtime", "agora", file), "fixture DLL");
  },
  tarExecutable: () => "fixture-tar",
}));

it.each(["archive-failure", "existing", "output-created", "dirty", "raw-asset", "raw-digest-mismatch", "bad-agora-probe"] as const)(
  "cleans only this App candidate's incomplete output (%s)", async (scenario) => {
    const root = mkdtempSync(join(tmpdir(), "piik-app-candidate-"));
    const server = join(root, "server");
    const output = join(root, "output");
    const previousArguments = process.argv;
    source.workspace = join(root, "workspace");
    source.output = output;
    source.scenario = scenario;
    source.assembled = false;
    source.agoraPath = "";
    source.probedAgora = false;
    vi.stubGlobal("fetch", vi.fn(async () => new Response("fixture tunnel")));
    try {
      mkdirSync(server);
      writeFileSync(join(server, "server.release.json"), JSON.stringify({ version: "development" }));
      if (scenario === "existing") {
        mkdirSync(output);
        writeFileSync(join(output, "user.txt"), "keep");
      }
      process.argv = [process.execPath, "package-app-candidate.mjs", server, "fixture", output];
      const rawAsset = scenario === "raw-asset" || scenario === "raw-digest-mismatch";
      if (rawAsset) {
        const asset = join(root, "raw-release-asset");
        writeFileSync(asset, scenario === "raw-asset" ? "fixture tunnel" : "wrong bytes");
        process.argv.push("--tunnel-asset", asset);
      }
      const agora = join(root, "agora input");
      if (scenario === "bad-agora-probe") {
        mkdirSync(agora);
        process.argv.push("--agora", `${agora}/../agora input`);
      }
      vi.resetModules();
      const candidate = import("../scripts/package-app-candidate.mjs");
      const expected = { "archive-failure": "archive interrupted", existing: "must not already exist",
        "output-created": "EEXIST", dirty: "clean Git checkout", "raw-asset": "archive interrupted",
        "raw-digest-mismatch": "digest does not match the pinned release",
        "bad-agora-probe": "Packaged Agora publisher probe is invalid" }[scenario];
      await expect(candidate).rejects.toThrow(expected);
      if (scenario === "existing" || scenario === "output-created") {
        expect(readFileSync(join(output, "user.txt"), "utf8")).toBe("keep");
      } else {
        expect(existsSync(output)).toBe(false);
      }
      expect(source.assembled).toBe(scenario === "archive-failure" || scenario === "output-created" ||
        scenario === "raw-asset" || scenario === "bad-agora-probe");
      if (rawAsset) expect(fetch).not.toHaveBeenCalled();
      if (scenario === "bad-agora-probe") {
        expect(source.agoraPath).toBe(agora);
        expect(source.probedAgora).toBe(true);
      }
      expect(existsSync(source.workspace)).toBe(false);
    } finally {
      process.argv = previousArguments;
      vi.unstubAllGlobals();
      rmSync(root, { recursive: true, force: true });
    }
  },
);
