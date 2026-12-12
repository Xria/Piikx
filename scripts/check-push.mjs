import { execFileSync, spawn } from "node:child_process";
import { once } from "node:events";
import { readFileSync } from "node:fs";
import { BlockList, isIPv4, isIPv6 } from "node:net";
import { createInterface } from "node:readline";

// Permit only local listeners, loopback and IANA documentation addresses.
const examples = new BlockList();
examples.addAddress("0.0.0.0");
examples.addSubnet("127.0.0.0", 8);
for (const network of ["192.0.2.0", "198.51.100.0", "203.0.113.0"]) examples.addSubnet(network, 24);
examples.addAddress("::", "ipv6");
examples.addAddress("::1", "ipv6");
examples.addSubnet("2001:db8::", 32, "ipv6");
examples.addSubnet("3fff::", 20, "ipv6");

const credentialName = /(?:password|passwd|api[_-]?key|access[_-]?key|secret|token|probe_token_\w+|agora_app_(?:certificate|id))$/i;
const assignment = /(?<![\w.])([\w-]+)["']?\s*(?::?=|:)\s*(?:"([^"]{8,})"|'([^']{8,})'|([^\s"'();{},]{8,})(?=\s*(?:$|#)))/g;

function sensitive(text, fixture = false) {
  for (const [ip] of text.matchAll(/(?<![a-z0-9]|\d\.)(?:\d{1,3}\.){3}\d{1,3}(?!\d|\.\d)/gi)) {
    if (isIPv4(ip) && !examples.check(ip)) return "IPv4";
  }
  for (const [ip] of text.matchAll(/(?<![\da-f:])(?:[\da-f]{0,4}:){2,8}[\da-f]{0,4}(?![\da-f:]|\.\d)/gi)) {
    if (isIPv6(ip) && !examples.check(ip, "ipv6")) return "IPv6";
  }
  if (/-----BEGIN (?:[A-Z0-9 ]+ )?PRIVATE KEY(?: BLOCK)?-----/.test(text)) return "private key";
  if (/\b(?:gh[pousr]_|github_pat_|sk-|xox[baprs]-|Bearer )[a-zA-Z0-9._-]{20,}|\b(?:AKIA|ASIA)[A-Z0-9]{16}\b/i.test(text)) return "access token";
  for (const [, host] of text.matchAll(/\b[a-z]+:\/\/[^/\s:@]+:[^/\s@]+@([\w.-]+)/gi)) {
    if (!fixture || !/\.(?:test|invalid)$/i.test(host)) return "URL credentials";
  }

  for (const [, name, double, single, bare] of text.matchAll(assignment)) {
    if (!credentialName.test(name)) continue;
    const value = (double ?? single ?? bare).trim();
    if (/^(?:\$|<|process\.env\.|(?:example|your|change-?me)(?:[ _-]|$))/i.test(value)) continue;
    if (fixture && /^(?:(?:test|dummy|fake|ignored)[ _-]|[a-z]+[ -](?:password|secret|token)$)/.test(value)) continue;
    return "possible credential";
  }
}

const privateFile = /(?:^|\/)(?:[^/]*\.env(?:\.(?!example$)[^/]+)?|id_(?:rsa|ed25519|ecdsa)|[^/]+\.(?:key|pem|p12|pfx|sqlite))$/i;
let findings = 0;

function report(oid, location, kind) {
  if (!kind) return;
  if (++findings <= 20) console.error("  %s %s (%s)", oid.slice(0, 12), location, kind);
}

function git(...args) {
  return execFileSync("git", args, { encoding: "utf8", stdio: ["ignore", "pipe", "ignore"] }).trim();
}

async function scan(local, remote) {
  // Annotated tags have their own message in addition to the history they name.
  while (git("cat-file", "-t", local) === "tag") {
    const tag = git("cat-file", "tag", local);
    report(local, "tag", sensitive(tag));
    local = tag.match(/^object ([0-9a-f]+)\n/)[1];
  }
  const base = /^0+$/.test(remote) ? ["--not", "--remotes=fork"] : ["^" + remote + "^{commit}"];
  // Walk every commit, including intermediate additions and merge resolutions.
  // NUL delimiters keep arbitrary commit messages separate from patch headers.
  const log = spawn("git", [
    "-c", "core.quotePath=false", "log", "--format=%x00%H%n%B%n%x00", "--no-notes", "--no-show-signature",
    "--root", "--diff-merges=first-parent", "--no-renames", "--no-prefix", "--no-color",
    "--no-ext-diff", "--no-textconv", "--unified=0", "-p", local + "^{commit}", ...base, "--",
  ], { stdio: ["ignore", "pipe", "ignore"] });
  const closed = once(log, "close");
  let oid, file, fixture, message = false, lineNumber = 0;
  for await (const line of createInterface({ input: log.stdout, crlfDelay: Infinity })) {
    if (line.startsWith("\0")) {
      message = line.length > 1;
      if (message) oid = line.slice(1);
    } else if (message) {
      report(oid, "commit message", sensitive(line));
    } else if (line.startsWith("diff --git ")) {
      // With prefixes and rename detection disabled the two paths are identical.
      const path = line.match(/^diff --git (.+) \1$/)[1].replace(/^"|"$/g, "");
      file = sensitive(path) ? "[redacted path]" : path;
      fixture = /(?:_test\.go|\.test\.tsx?)$/.test(path);
      lineNumber = 0;
    } else if (line.startsWith("new file mode ")) {
      if (file === "[redacted path]" || privateFile.test(file)) report(oid, file, "sensitive file");
    } else if (line.startsWith("@@ ")) {
      lineNumber = Number(line.match(/ \+(\d+)/)[1]);
    } else if (lineNumber && line.startsWith("+")) {
      report(oid, file + ":" + lineNumber++, sensitive(line.slice(1), fixture));
    }
  }
  if ((await closed)[0] !== 0) throw new Error("Cannot read commit range");
}

try {
  for (const line of readFileSync(0, "utf8").split(/\r?\n/)) {
    if (!line) continue;
    const [, local, ref, remote] = line.match(/^\S+ ([0-9a-f]{40}|[0-9a-f]{64}) (\S+) ([0-9a-f]{40}|[0-9a-f]{64})$/);
    if (/^0+$/.test(local)) continue;
    report(local, "destination ref", sensitive(ref));
    await scan(local, remote);
  }
  if (findings) {
    console.error("Push blocked: %d sensitive finding(s). Remove them from the outgoing history and retry.", findings);
    process.exitCode = 1;
  }
} catch {
  console.error("Push blocked: could not inspect all outgoing commits. Check hook input and local fork history.");
  process.exitCode = 1;
}
