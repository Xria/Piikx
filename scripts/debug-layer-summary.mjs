// Summarize one reproduction's Debug exports layer by layer: capture -> encode
// -> send -> Viewer decode. Inputs from the SAME run, in any combination:
//   piik-browser-*.json  Browser Host or Viewer report (Help -> Web report)
//   viewer-*.json.gz     Viewer report collected by the Hosted Server
//   *.zip                App Debug ZIP (D in the App terminal)
//   *.log                App logs already extracted from that ZIP
// Usage: node scripts/debug-layer-summary.mjs [--threshold 50] [--timeline] [--csv out.csv] files...
// Read-only; it neither changes nor uploads the reports.
import { mkdtempSync, readFileSync, readdirSync, rmSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { basename, extname, join } from "node:path";
import { gunzipSync } from "node:zlib";
import { extractZip } from "./archive-tool.mjs";

// WebRTC VideoStreamEncoder drop reasons from the helper's encoder-stats line.
// dropRate is the FrameDropper (encoder output above target, untrusted rate control).
const DROPS = { dropRate: "droppedRateLimiter", dropQueue: "droppedQueue", dropCwnd: "droppedCongestionWindow",
  dropEnc: "droppedEncoder", dropCap: "droppedCapturer", dropTs: "droppedTimestamp" };
const SEND_ROLES = new Set(["send", "pool-producer", "agora-send"]);
const RECEIVE_ROLES = new Set(["receive", "native-preview"]);
const COLUMNS = {
  // Browser display capture: frames the capture track delivered, the isolation
  // pipe read from its Processor and wrote to the sender track. capFps needs the
  // browser's MediaStreamTrack video stats; pipeDrop is delivered minus read.
  "browser-pipe": ["capFps", "readFps", "outFps", "pipeDrop", "discarded"],
  "browser-send": ["codec", "encoder", "srcFps", "encFps", "sentFps", "size", "kbps", "targetKbps", "availOutKbps",
    "qp", "encMs", "sendDelayMs", "limit", "lossPct", "rttMs", "nack", "pli", "path"],
  "browser-receive": ["codec", "decoder", "recvFps", "decFps", "dropFps", "size", "kbps", "qp", "decMs", "jbMs",
    "freezes", "freezeMs", "lossPct", "nack", "pli", "rttMs", "path"],
  "native-encoder": ["codec", "inFps", "encFps", "size", "kbps", "targetKbps", "adjustedKbps", "appliedKbps", "ceilingKbps", "qp", "encMs",
    "usagePct", ...Object.keys(DROPS), "limit", "qualityAdapt", "cpuAdapt"],
  "native-transport": ["targetKbps", "pending", "capacity", "pacerDrop"],
  // Agora SDK view of its sender: requested and effective caps (the effective
  // one includes any server-pushed limit), the SDK target and the H.264 switch.
  "agora-sender": ["requestKbps", "capKbps", "serverKbps", "sdkTargetKbps", "sdkSendKbps", "sdkSendFps", "captureFps", "h264Pref"],
};
const FPS_KEY = { "browser-pipe": "outFps", "browser-send": "encFps", "browser-receive": "decFps", "native-encoder": "encFps" };
// capture: frames the capturer produced. source: frames reaching the encoder,
// after the Browser isolation pipe; native capture feeds its encoder directly.
const STAGES = ["capture", "source", "encode", "send", "decode"];
const CHAIN = [["capture", "browser-pipe", "capFps"], ["capture", "native-encoder", "inFps"],
  ["source", "browser-pipe", "outFps"], ["source", "browser-send", "srcFps"],
  ["encode", "browser-send", "encFps"], ["encode", "native-encoder", "encFps"],
  ["send", "browser-send", "sentFps"], ["decode", "browser-receive", "decFps"]];

const num = (value) => typeof value === "number" && Number.isFinite(value) ? value : null;
// Counter deltas; a missing value or reset counter is unknown, not zero.
const delta = (current, previous, key) => {
  const a = num(current?.[key]), b = num(previous?.[key]);
  return a === null || b === null || a < b ? null : a - b;
};
const ratio = (top, bottom, scale = 1) => top === null || !bottom ? null : top / bottom * scale;
const size = (record) => record?.frameWidth && record?.frameHeight ? `${record.frameWidth}x${record.frameHeight}` : null;
const time = (text) => { const value = Date.parse(text ?? ""); return Number.isNaN(value) ? null : value; };
const formatUtc8Iso = (epochMs) => new Date(epochMs + 8 * 3_600_000).toISOString().slice(0, -1) + "+08:00";

function codecName(codec) {
  if (!codec?.mimeType) return null;
  const profile = /profile-level-id=([0-9a-f]{6})/i.exec(codec.sdpFmtpLine ?? "");
  return codec.mimeType.split("/").at(-1) + (profile ? `(${profile[1].toLowerCase()})` : "");
}

function pipeRow(details, at, source, previous) {
  const owner = String(details.connectionId ?? details.producerId ?? "?").slice(0, 8);
  const key = `${source}|pipe|${owner}|${details.senderTrackId ?? ""}`;
  const current = { stats: details.videoFrameStats ?? {}, pipe: details.framePipe ?? {} };
  const prior = previous.get(key);
  previous.set(key, { at, ...current });
  const seconds = prior ? (at - prior.at) / 1000 : 0;
  if (seconds <= 0 || !details.framePipe) return null;
  const delivered = delta(current.stats, prior.stats, "deliveredFrames"), read = delta(current.pipe, prior.pipe, "read");
  return { at, source, layer: "browser-pipe", stream: `sender-input:${owner}`, values: {
    capFps: ratio(delivered, seconds), readFps: ratio(read, seconds),
    outFps: ratio(delta(current.pipe, prior.pipe, "written"), seconds),
    pipeDrop: delivered === null || read === null ? null : Math.max(0, delivered - read),
    discarded: delta(current.stats, prior.stats, "discardedFrames"),
  } };
}

function browserRows(report, source) {
  const rows = [], previous = new Map();
  for (const event of report.events ?? []) {
    const details = event.details ?? {}, at = time(event.at);
    if (event.scope === "capture" && event.event === "track" && details.role === "sender-input" && at !== null) {
      const row = pipeRow(details, at, source, previous);
      if (row) rows.push(row);
      continue;
    }
    if (event.scope === "agora" && event.event === "sender" && at !== null) {
      rows.push({
        at, source, layer: "agora-sender", stream: `agora:${String(details.connectionId ?? "?").slice(0, 8)}`,
        serverH264Profiles: details.serverH264Profiles, serverVideoFeedbacks: details.serverVideoFeedbacks,
        values: {
          requestKbps: ratio(num(details.requestedBitrate), 1000), capKbps: ratio(num(details.encodingMaxBitrate), 1000),
          serverKbps: num(details.serverMaxKbps), sdkTargetKbps: ratio(num(details.targetSendBitrate), 1000),
          sdkSendKbps: ratio(num(details.sendBitrate), 1000), sdkSendFps: num(details.sendFrameRate),
          captureFps: num(details.captureFrameRate), h264Pref: details.h264Profile || "default",
        },
      });
      continue;
    }
    if (event.scope !== "webrtc" || event.event !== "stats" || at === null) continue;
    const role = details.role;
    if (!SEND_ROLES.has(role) && !RECEIVE_ROLES.has(role)) continue;
    const connection = String(details.connectionId ?? details.producerId ?? "?").slice(0, 8);
    const stats = (details.stats ?? []).filter((record) => record && typeof record === "object");
    const byId = new Map(stats.map((record) => [record.id, record]));
    const transport = stats.find((record) => record.type === "transport" && byId.has(record.selectedCandidatePairId));
    const pair = transport ? byId.get(transport.selectedCandidatePairId) : {};
    const selected = details.ice?.selected?.[0] ?? {};
    const path = selected.localType || selected.remoteType ? `${selected.localType}->${selected.remoteType}` : null;
    for (const record of stats) {
      if ((record.kind ?? record.mediaType) !== "video" || !["outbound-rtp", "inbound-rtp"].includes(record.type)) continue;
      const key = `${source}|${connection}|${record.type}|${record.ssrc}|${record.rid ?? ""}`;
      const prior = previous.get(key);
      previous.set(key, { at, record });
      const seconds = prior ? (at - prior.at) / 1000 : 0;
      if (seconds <= 0) continue;
      const old = prior.record, codec = codecName(byId.get(record.codecId));
      const stream = `${role}:${connection}${record.rid ? `:${record.rid}` : ""}`;
      if (record.type === "outbound-rtp") {
        const remote = stats.find((other) => other.type === "remote-inbound-rtp" && other.localId === record.id) ?? {};
        const frames = delta(record, old, "framesEncoded");
        rows.push({ at, source, layer: "browser-send", stream, values: {
          codec, encoder: record.encoderImplementation ?? null,
          srcFps: num(byId.get(record.mediaSourceId)?.framesPerSecond),
          encFps: ratio(frames, seconds), sentFps: ratio(delta(record, old, "framesSent"), seconds), size: size(record),
          kbps: ratio(delta(record, old, "bytesSent"), seconds, 8 / 1000), targetKbps: ratio(num(record.targetBitrate), 1000),
          availOutKbps: ratio(num(pair?.availableOutgoingBitrate), 1000), qp: ratio(delta(record, old, "qpSum"), frames),
          encMs: ratio(delta(record, old, "totalEncodeTime"), frames, 1000),
          sendDelayMs: ratio(delta(record, old, "totalPacketSendDelay"), delta(record, old, "packetsSent"), 1000),
          limit: record.qualityLimitationReason ?? null, lossPct: ratio(num(remote.fractionLost), 1, 100),
          rttMs: ratio(num(remote.roundTripTime) ?? num(pair?.currentRoundTripTime) ?? num(selected.currentRoundTripTime), 1, 1000),
          nack: delta(record, old, "nackCount"), pli: delta(record, old, "pliCount"), path,
        } });
      } else {
        const frames = delta(record, old, "framesDecoded");
        const received = delta(record, old, "packetsReceived"), lost = delta(record, old, "packetsLost");
        rows.push({ at, source, layer: "browser-receive", stream, values: {
          codec, decoder: record.decoderImplementation ?? null, recvFps: ratio(delta(record, old, "framesReceived"), seconds),
          decFps: ratio(frames, seconds), dropFps: ratio(delta(record, old, "framesDropped"), seconds), size: size(record),
          kbps: ratio(delta(record, old, "bytesReceived"), seconds, 8 / 1000), qp: ratio(delta(record, old, "qpSum"), frames),
          decMs: ratio(delta(record, old, "totalDecodeTime"), frames, 1000),
          jbMs: ratio(delta(record, old, "jitterBufferDelay"), delta(record, old, "jitterBufferEmittedCount"), 1000),
          freezes: delta(record, old, "freezeCount"), freezeMs: ratio(delta(record, old, "totalFreezesDuration"), 1, 1000),
          lossPct: lost === null ? null : ratio(lost, (received ?? 0) + lost, 100),
          nack: delta(record, old, "nackCount"), pli: delta(record, old, "pliCount"),
          rttMs: ratio(num(pair?.currentRoundTripTime) ?? num(selected.currentRoundTripTime), 1, 1000), path,
        } });
      }
    }
  }
  return rows;
}

function appLogTexts(file) {
  if (extname(file).toLowerCase() !== ".zip") return [readFileSync(file, "utf8")];
  const directory = mkdtempSync(join(tmpdir(), "piik-debug-"));
  try {
    extractZip(file, directory);
    const texts = [];
    const visit = (folder) => {
      for (const name of readdirSync(folder)) {
        const path = join(folder, name);
        if (statSync(path).isDirectory()) visit(path);
        else if (/\.log(\.\d+)?$|\.jsonl$/i.test(name)) texts.push(readFileSync(path, "utf8"));
      }
    };
    visit(directory);
    return texts;
  } finally {
    rmSync(directory, { recursive: true, force: true });
  }
}

function appRows(file, source) {
  const rows = [], previous = new Map();
  let congestion = 0;
  for (const text of appLogTexts(file)) {
    for (const line of text.split(/\r?\n/)) {
      let entry;
      try { entry = JSON.parse(line); } catch { continue; }
      const at = time(entry.time);
      if (at === null) continue;
      const helper = typeof entry.line === "string" ? entry.line : "", message = String(entry.msg ?? "");
      if (helper.startsWith("event=encoder-stats")) {
        const values = Object.fromEntries([...helper.matchAll(/(\w+)=(\S+)/g)].map((match) => [match[1], match[2]]));
        const numbers = Object.fromEntries(Object.entries(values).filter(([, value]) => /^-?\d+(\.\d+)?$/.test(value))
          .map(([key, value]) => [key, Number(value)]));
        const stream = `${entry.library ?? "capture"}#${values.output ?? "?"}`;
        const prior = previous.get(stream);
        previous.set(stream, numbers);
        const frames = prior ? delta(numbers, prior, "outputFrames") : null;
        const drops = Object.fromEntries(Object.entries(DROPS).map(([name, key]) => [name, delta(numbers, prior, key)]));
        const limits = [["cpu-res", "cpuResolutionLimited"], ["cpu-fps", "cpuFpsLimited"],
          ["bw-res", "bandwidthResolutionLimited"], ["bw-fps", "bandwidthFpsLimited"]]
          .filter(([, key]) => values[key] === "1" || values[key] === "true").map(([name]) => name);
        rows.push({ at, source, layer: "native-encoder", stream, values: {
          codec: values.codec ?? null, inFps: num(numbers.inputFps), encFps: num(numbers.encodeFps),
          size: numbers.outputWidth && numbers.outputHeight ? `${numbers.outputWidth}x${numbers.outputHeight}` : null,
          kbps: ratio(num(numbers.encodedBitrate), 1000), targetKbps: ratio(num(numbers.targetBitrate), 1000),
          adjustedKbps: ratio(num(numbers.adjustedBitrate), 1000), appliedKbps: ratio(num(numbers.appliedBitrate), 1000),
          ceilingKbps: ratio(num(numbers.ceilingBitrate), 1000), qp: prior ? ratio(delta(numbers, prior, "qpSum"), frames) : null,
          encMs: num(numbers.averageEncodeTimeMs), usagePct: num(numbers.encodeUsagePercent), ...drops,
          limit: limits.join(",") || "none", qualityAdapt: num(numbers.qualityAdaptations), cpuAdapt: num(numbers.cpuAdaptations),
        } });
      } else if (message === "media-stats" && entry.scope === "forwarding") {
        const stream = String(entry.rtcPeerId ?? "?").slice(0, 8), key = `transport#${stream}`;
        const prior = previous.get(key);
        previous.set(key, entry.egress);
        rows.push({ at, source, layer: "native-transport", stream, values: {
          targetKbps: ratio(num(entry.targetBitrate), 1000), pending: num(entry.pendingPackets), capacity: num(entry.packetCapacity),
          pacerDrop: delta(entry.egress, prior, "DroppedPackets"),
        } });
      } else if (message.includes("congestion state change")) {
        congestion++;
      }
    }
  }
  return { rows, congestion };
}

const format = (key, value) => value === null || value === undefined ? "-"
  : typeof value === "number" ? value.toFixed(/Ms$|Pct$|^qp$/.test(key) ? 1 : 0) : String(value);
const median = (values) => {
  const sorted = values.filter((value) => typeof value === "number").sort((a, b) => a - b);
  if (!sorted.length) return null;
  const middle = Math.floor(sorted.length / 2);
  return sorted.length % 2 ? sorted[middle] : (sorted[middle - 1] + sorted[middle]) / 2;
};
const groupRows = (rows) => {
  const groups = new Map();
  for (const row of rows) {
    const key = `${row.layer}|${row.source}|${row.stream}`;
    if (!groups.has(key)) groups.set(key, []);
    groups.get(key).push(row);
  }
  return groups;
};

function printTimeline(rows) {
  for (const items of groupRows(rows).values()) {
    const { layer, source, stream } = items[0], columns = COLUMNS[layer];
    console.log(`\n== ${layer}  [${source}]  ${stream}`);
    console.log(["time(UTC+8)", ...columns].map((cell) => cell.padStart(11)).join(" "));
    for (const row of items) {
      const clock = formatUtc8Iso(row.at).slice(11, 19);
      console.log([clock, ...columns.map((key) => format(key, row.values[key]).slice(0, 10))].map((cell) => cell.padStart(11)).join(" "));
    }
  }
}

function printSummary(rows, threshold) {
  console.log(`\n==== Summary (fps threshold ${threshold}) ====`);
  for (const items of groupRows(rows).values()) {
    const { layer, stream } = items[0], values = items.map((row) => row.values);
    const parts = [`${layer.padEnd(17)} ${stream.slice(0, 30).padEnd(30)} samples=${items.length}`];
    for (const key of ["capFps", "readFps", "outFps", "srcFps", "inFps", "encFps", "sentFps", "recvFps", "decFps",
      "kbps", "targetKbps", "adjustedKbps", "appliedKbps", "availOutKbps", "capKbps", "serverKbps", "sdkTargetKbps",
      "qp", "encMs", "jbMs", "lossPct", "rttMs"]) {
      const value = median(values.map((entry) => entry[key]));
      if (value !== null) parts.push(`${key}~${format(key, value)}`);
    }
    const fps = values.map((entry) => entry[FPS_KEY[layer]]).filter((value) => typeof value === "number");
    if (fps.length) parts.push(`below${threshold}=${Math.round(100 * fps.filter((value) => value < threshold).length / fps.length)}%`);
    // Drop counters are interval deltas: report run totals, not medians.
    const total = (key) => values.reduce((sum, entry) => sum + (num(entry[key]) ?? 0), 0);
    const drops = [...Object.keys(DROPS), "pacerDrop", "pipeDrop"].filter((key) => key in values[0] && total(key) > 0);
    if (drops.length) parts.push(`drops=${drops.map((key) => `${key}:${total(key)}`).join(",")}`);
    const distinct = (key) => [...new Set(values.map((entry) => entry[key]).filter((value) => value && value !== "none"))];
    if (distinct("size").length) parts.push(`sizes=${distinct("size").join(",")}`);
    if (distinct("limit").length) parts.push(`limits=${distinct("limit").join(",")}`);
    if (distinct("h264Pref").length) parts.push(`h264Pref=${distinct("h264Pref").join(",")}`);
    if (layer === "agora-sender") {
      for (const key of ["serverH264Profiles", "serverVideoFeedbacks"]) {
        const advertised = new Set(items.flatMap((row) => row[key] ?? []));
        if (advertised.size) parts.push(`${key}=${[...advertised].join(",")}`);
      }
    }
    const implementation = [...distinct("encoder"), ...distinct("decoder")];
    if (distinct("codec").length) parts.push(`codec=${distinct("codec").join(",")}${implementation.length ? `[${implementation.join(",")}]` : ""}`);
    console.log(`  ${parts.join("  ")}`);
  }
  // Two-second windows: the first chain layer below the threshold.
  const windows = new Map();
  for (const row of rows) {
    for (const [name, layer, key] of CHAIN) {
      const value = row.values[key];
      if (row.layer !== layer || typeof value !== "number") continue;
      const window = Math.floor(row.at / 2000);
      if (!windows.has(window)) windows.set(window, {});
      const bucket = windows.get(window);
      bucket[name] = Math.min(bucket[name] ?? value, value);
    }
  }
  const counts = {};
  for (const bucket of windows.values()) {
    const first = STAGES.find((name) => name in bucket && bucket[name] < threshold);
    if (first) counts[first] = (counts[first] ?? 0) + 1;
  }
  console.log(`\nFirst layer below threshold per 2 s window (${STAGES.join(" -> ")}):`);
  if (!Object.keys(counts).length) console.log(`  none below ${threshold} fps in ${windows.size} windows`);
  for (const [name, count] of Object.entries(counts)) console.log(`  ${name.padEnd(8)} ${count} of ${windows.size} windows`);
  console.log("  Layers missing from the supplied files are skipped; supply Host, Viewer and App reports from one run.");
}

function writeCsv(rows, file) {
  const keys = [...new Set(rows.flatMap((row) => Object.keys(row.values)))].sort();
  const cell = (value) => value === null || value === undefined ? "" : /[",\n]/.test(String(value)) ? `"${String(value).replaceAll("\"", "\"\"")}"` : String(value);
  const lines = [["time", "source", "layer", "stream", ...keys].join(",")];
  for (const row of rows) lines.push([formatUtc8Iso(row.at), row.source, row.layer, row.stream, ...keys.map((key) => row.values[key])].map(cell).join(","));
  writeFileSync(file, `${lines.join("\n")}\n`);
}

const args = process.argv.slice(2), files = [];
let threshold = 50, timeline = false, csv = null;
for (let index = 0; index < args.length; index++) {
  if (args[index] === "--threshold") threshold = Number(args[++index]);
  else if (args[index] === "--timeline") timeline = true;
  else if (args[index] === "--csv") csv = args[++index];
  else files.push(args[index]);
}
if (!files.length || !Number.isFinite(threshold) || (csv !== null && !csv)) {
  console.error("Usage: node scripts/debug-layer-summary.mjs [--threshold 50] [--timeline] [--csv out.csv] files...");
  process.exit(2);
}
const rows = [];
for (const file of files) {
  const compressed = /\.json\.gz$/i.test(file);
  const source = basename(file, extname(file)).slice(0, 28);
  if (compressed || extname(file).toLowerCase() === ".json") {
    const text = compressed ? gunzipSync(readFileSync(file), { maxOutputLength: 10 << 20 }).toString("utf8")
      : readFileSync(file, "utf8");
    const report = JSON.parse(text);
    const found = browserRows(report, source);
    console.log(`[${source}] Browser report ${report.history?.firstAt ?? "?"} .. ${report.history?.lastAt ?? "?"}`
      + ` evicted=${report.history?.evictedEvents ?? "?"} partial=${report.partial ?? "?"} video samples=${found.length}`);
    rows.push(...found);
  } else {
    const { rows: found, congestion } = appRows(file, source);
    console.log(`[${source}] App logs encoder samples=${found.filter((row) => row.layer === "native-encoder").length}`
      + ` transport samples=${found.filter((row) => row.layer === "native-transport").length} congestion events=${congestion}`);
    rows.push(...found);
  }
}
if (!rows.length) {
  console.error("No video samples found. Enable Debug before the share starts.");
  process.exit(1);
}
rows.sort((a, b) => a.at - b.at);
if (timeline) printTimeline(rows);
printSummary(rows, threshold);
if (csv) {
  writeCsv(rows, csv);
  console.log(`\nCSV: ${csv}`);
}
