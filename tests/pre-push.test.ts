import { execFileSync, spawnSync } from "node:child_process";
import { copyFileSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { expect, it } from "vitest";

const hooks = fileURLToPath(new URL("../.githooks", import.meta.url));
const scanner = new URL("../scripts/check-push.mjs", import.meta.url);
const fork = "https://github.com/Xria/Piikx";
const ip = [10, 19, 24, 75].join(".");
const ipv6 = ["fd12", "abcd", "", "8"].join(":");

function repository() {
  const cwd = mkdtempSync(join(tmpdir(), "piik-pre-push-"));
  const git = (...args: string[]) => execFileSync("git", args, { cwd, encoding: "utf8" }).trim();
  git("init", "--quiet", "--initial-branch=piikx");
  git("config", "user.name", "Piik test");
  git("config", "user.email", "fixture@example.invalid");
  git("config", "commit.gpgSign", "false");
  git("config", "core.autocrlf", "false");
  git("config", "core.hooksPath", ".git/hooks");
  mkdirSync(join(cwd, "scripts"));
  copyFileSync(scanner, join(cwd, "scripts/check-push.mjs"));
  const write = (path: string, data: string | Buffer) => writeFileSync(join(cwd, path), data);
  function commit(text: string, message = "update") {
    write("notes file.md", text);
    git("add", "-f", "notes file.md");
    git("commit", "--quiet", "--allow-empty", "-m", message);
    return git("rev-parse", "HEAD");
  }
  const base = commit(ip + "\n");
  git("update-ref", "refs/remotes/fork/piikx", base);
  const zero = "0".repeat(base.length);
  function check(local: string, remote = base, url = fork, extra = "") {
    write("refs", "HEAD " + local + " refs/heads/piikx " + remote + "\n" + extra);
    return spawnSync("git", ["-c", "core.hooksPath=" + hooks, "hook", "run", "--to-stdin=refs",
      "pre-push", "--", "fork", url], { cwd, encoding: "utf8" });
  }
  return { git, write, commit, base, zero, check, cleanup: () => rmSync(cwd, { recursive: true, force: true }) };
}

it("keeps the fork restriction and checks only outgoing changes, including new refs", () => {
  const { commit, base, write, zero, check, cleanup } = repository();
  try {
    const clean = commit(ip + "\n127.0.0.1 0.0.0.0 :: ::1 192.0.2.9 198.51.100.5 203.0.113.1 [2001:db8::5]\n");
    write("notes file.md", ipv6);
    expect(check(clean, base, fork + ".git").status).toBe(0);
    expect(check(clean, zero).status).toBe(0);
    expect(check(zero).status).toBe(0);
    expect(check(clean, base, "https://example.org/Piik").stderr).toContain("only to the fork");
    expect(check(clean, "1".repeat(base.length)).stderr).toContain("could not inspect");
  } finally {
    cleanup();
  }
});

it("blocks intermediate leaks and sensitive files without echoing their contents", () => {
  const { git, write, commit, base, zero, check, cleanup } = repository();
  try {
    const token = "ghp_" + "x".repeat(36);
    const password = "z".repeat(16) + "!42";
    write("local.key", Buffer.from([0, 1, 2]));
    write("probe.test.ts", token + "\n[" + ipv6 + "]:443\n" + ip + "\n");
    git("add", "-f", "local.key", "probe.test.ts");
    const bad = commit(["normal", "++ https://" + ip + ":443", "API_KEY=" + password,
      "-----BEGIN " + "OPENSSH PRIVATE KEY-----"].join("\n"), "endpoint " + ip);
    git("rm", "--quiet", "local.key", "probe.test.ts");
    const tip = commit("clean");
    const result = check(base, base, fork, "HEAD " + tip + " refs/heads/new " + zero + "\n");
    expect(result.status).toBe(1);
    expect(result.stderr).toContain(bad.slice(0, 12) + " notes file.md:2 (IPv4)");
    expect(result.stderr).toContain("probe.test.ts:3 (IPv4)");
    for (const kind of ["commit message", "IPv6", "private key", "access token", "possible credential", "local.key"]) {
      expect(result.stderr).toContain(kind);
    }
    for (const value of [ip, ipv6, token, password]) expect(result.stderr).not.toContain(value);
    expect(check(tip, bad).status).toBe(0);
  } finally {
    cleanup();
  }
});

it("checks annotated tags and changes introduced by a merge itself", () => {
  const { git, write, commit, base, zero, check, cleanup } = repository();
  try {
    git("tag", "--no-sign", "-a", "sample", "-m", "endpoint " + ip);
    expect(check(git("rev-parse", "sample"), zero).stderr).toContain("tag (IPv4)");
    const side = commit("side");
    git("switch", "--quiet", "-c", "other", base);
    write("merged.txt", "https://" + [8, 8, 4, 4].join("."));
    git("add", "merged.txt");
    const merge = git("commit-tree", git("write-tree"), "-p", base, "-p", side, "-m", "merge");
    expect(check(merge).stderr).toContain(merge.slice(0, 12) + " merged.txt:1 (IPv4)");
  } finally {
    cleanup();
  }
});
