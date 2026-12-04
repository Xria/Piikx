import { execFileSync } from "node:child_process";
import { constants, copyFileSync, existsSync, lstatSync, mkdirSync, mkdtempSync, readFileSync, rmSync, rmdirSync } from "node:fs";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { parseArgs } from "node:util";
import { gunzipSync } from "node:zlib";

const destination = fileURLToPath(new URL("../test/remote", import.meta.url));
const reportName = /^viewer-\d{8}T\d{6}\.\d{9}(?:Z|\+0800)-r[1-9]\d{3}-\d+\.json\.gz$/;
const usage = "Usage: node scripts/pull-viewer-reports.mjs <ssh-host-or-user@host> [--identity <key-file>] [--deploy-dir /root/piik]";

function shellQuote(value) {
  return `'${value.replaceAll("'", "'\\''")}'`;
}

function pull(server, identity, deployDirectory) {
  mkdirSync(destination, { recursive: true });
  const options = ["-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=10"];
  if (identity) options.push("-o", "IdentitiesOnly=yes", "-i", identity);

  const remote = `set -eu
cd -- ${shellQuote(deployDirectory)}
container=$(docker compose ps -q piik)
if [ -z "$container" ]; then printf 'Piik container is not running\\n' >&2; exit 1; fi
volume=$(docker inspect --format '{{range .Mounts}}{{if eq .Destination "/home/nonroot"}}{{.Source}}{{end}}{{end}}' "$container")
case "$volume" in
  /*) ;;
  *) printf 'Piik data volume not found\\n' >&2; exit 1 ;;
esac
directory="$volume/logs/viewer-reports"
if [ ! -d "$directory" ]; then exit 0; fi
printf '%s\\n' "$directory"
find "$directory" -maxdepth 1 -type f -name 'viewer-*.json.gz' -printf '%f\\n'
`;
  let listing;
  try {
    listing = execFileSync("ssh", [...options, server, "sh -s"], {
      input: remote, encoding: "utf8", stdio: ["pipe", "pipe", "inherit"], windowsHide: true,
    });
  } catch (error) {
    throw new Error(`Cannot list Piik reports over SSH (${error.code ?? error.status}).`);
  }
  const [directory, ...files] = listing.trimEnd().split(/\r?\n/);
  if (!directory) {
    console.log("The server has no viewer report directory yet.");
    return;
  }
  if (!/^\/[A-Za-z0-9_./ -]+$/.test(directory) || !directory.endsWith("/logs/viewer-reports")) {
    throw new Error("Unexpected report directory from the server.");
  }
  const reports = [...new Set(files.filter((name) => reportName.test(name)))].sort();
  const pending = reports.filter((name) => !existsSync(join(destination, name)));
  if (!pending.length) {
    console.log(`No new viewer reports (${reports.length} present on the server).`);
    return;
  }

  const staging = mkdtempSync(join(destination, ".pull-"));
  let saved = 0, skipped = 0;
  try {
    // A report can disappear between listing and transfer when the server rotates it.
    const commands = pending.map((name) => `-@get "${directory}/${name}" "${name}"`).join("\n") + "\n";
    try {
      execFileSync("sftp", [...options, "-b", "-", server], {
        cwd: staging, input: commands, stdio: ["pipe", "ignore", "inherit"], windowsHide: true,
      });
    } catch (error) {
      throw new Error(`Cannot transfer Piik reports over SFTP (${error.code ?? error.status}).`);
    }
    for (const name of pending) {
      const file = join(staging, name);
      const info = lstatSync(file, { throwIfNoEntry: false });
      if (!info?.isFile() || info.size > (1 << 20)) {
        skipped++;
        continue;
      }
      try {
        const report = JSON.parse(gunzipSync(readFileSync(file), { maxOutputLength: 10 << 20 }).toString("utf8"));
        if (!Array.isArray(report?.events)) throw new Error("Missing events");
      } catch {
        console.warn(`Invalid viewer report: ${name}`);
        skipped++;
        continue;
      }
      try {
        copyFileSync(file, join(destination, name), constants.COPYFILE_EXCL);
        saved++;
      } catch (error) {
        if (error.code !== "EEXIST") throw error;
      }
    }
  } finally {
    for (const name of pending) rmSync(join(staging, name), { force: true });
    rmdirSync(staging);
  }
  console.log(`Saved ${saved} new viewer reports to ${destination}`);
  if (skipped) throw new Error(`${skipped} reports became unavailable or could not be validated.`);
}

try {
  const { values, positionals } = parseArgs({ allowPositionals: true, options: {
    help: { type: "boolean" }, identity: { type: "string" }, "deploy-dir": { type: "string", default: "/root/piik" },
  } });
  if (values.help) console.log(usage);
  else if (positionals.length !== 1 || !/^[\w@][\w@.-]*$/.test(positionals[0])) {
    console.error(usage);
    process.exitCode = 2;
  } else pull(positionals[0], values.identity, values["deploy-dir"]);
} catch (error) {
  console.error(error.message);
  process.exitCode = 1;
}
