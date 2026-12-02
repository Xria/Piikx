#!/usr/bin/env node
// Compare real-time H.264 High and H.265 Main on 1080p60 screen content.
//
// Windows research tool: renders repository code and a Chinese document with a
// Chromium browser, builds lossless 10 s clips, encodes them through Media
// Foundation and NVENC with Piik-like real-time settings, scores PSNR/SSIM/VMAF
// and prints equal-quality rate differences. Requires an FFmpeg build with
// h264_mf, hevc_mf, h264_nvenc, hevc_nvenc and libvmaf.
//
// node scripts/h265-screen-bench.mjs --ffmpeg <ffmpeg.exe> --browser <chrome.exe> --out <dir>
//   [--clips code_scroll,...] [--encoders mf-h264,...] [--rates 0.5,1,...] [--jobs 4]
//   [--photos <a.jpg>,<b.jpg>]   (default: two Windows wallpapers)
//   --report-only                (recompute the report from <out>/results.json)
import { execFile } from "node:child_process";
import { existsSync, mkdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { parseArgs, promisify } from "node:util";

const run = promisify(execFile);
const repo = resolve(dirname(fileURLToPath(import.meta.url)), "..");
const { values: opt } = parseArgs({
  options: {
    ffmpeg: { type: "string" },
    browser: { type: "string" },
    out: { type: "string" },
    clips: { type: "string", default: "code_scroll,doc_pagejump,window_drag,mixed_video" },
    encoders: { type: "string", default: "mf-h264,mf-hevc,nv-h264,nv-hevc" },
    rates: { type: "string", default: "0.5,1,1.5,2,3,5,8,12,20" },
    jobs: { type: "string", default: "4" },
    photos: {
      type: "string",
      default: "C:/Windows/Web/Wallpaper/Spotlight/img14.jpg,C:/Windows/Web/Wallpaper/ThemeA/img22.jpg",
    },
    "report-only": { type: "boolean", default: false },
  },
});
if (!opt.out || (!opt["report-only"] && (!opt.ffmpeg || !opt.browser))) {
  console.error("usage: --ffmpeg <ffmpeg.exe> --browser <chrome.exe> --out <dir> (see header)");
  process.exit(2);
}

const FPS = 60;
const FRAMES = 600;
const GOP = FPS * 2; // Piik native H.264 GOP
const out = resolve(opt.out);
const ffmpeg = opt.ffmpeg;
const ffprobe = ffmpeg && join(dirname(ffmpeg), "ffprobe.exe");
const list = (s) => s.split(",").map((x) => x.trim()).filter(Boolean);
const big = { maxBuffer: 64 << 20, windowsHide: true };

// Media Foundation mirrors native/capture/windows/h264_encoder.cpp: CBR, no B
// pictures, 2 s GOP, quality-vs-speed 50. NVENC uses low-latency CBR with a
// half-second VBV and no lookahead or reordering. Both receive NV12.
const ENCODERS = {
  "mf-h264": () => ["-c:v", "h264_mf", "-hw_encoding", "1", "-rate_control", "cbr", "-quality", "50", "-profile:v", "100"],
  "mf-hevc": () => ["-c:v", "hevc_mf", "-hw_encoding", "1", "-rate_control", "cbr", "-quality", "50"],
  "nv-h264": (k) => ["-c:v", "h264_nvenc", ...nvenc(k), "-profile:v", "high"],
  "nv-hevc": (k) => ["-c:v", "hevc_nvenc", ...nvenc(k), "-profile:v", "main"],
};
function nvenc(k) {
  return ["-preset", "p4", "-tune", "ll", "-rc", "cbr", "-maxrate", `${k}k`, "-bufsize", `${Math.floor(k / 2)}k`,
    "-zerolatency", "1", "-delay", "0"];
}

// hevc_mf writes no VUI matrix. Without equal tags the filter graph converts one
// side and caps PSNR near 47 dB, so both inputs are compared as raw planes.
const TAGS = "setparams=colorspace=bt709:range=tv:color_primaries=bt709:color_trc=bt709";
const TO_YUV = "scale=out_color_matrix=bt709:out_range=tv,format=yuv420p";

const ff = (args, cwd) => run(ffmpeg, ["-hide_banner", "-loglevel", "error", "-y", ...args], { ...big, cwd });

const escape = (s) => s.replace(/[&<>"]/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;" })[c]);

function codePage() {
  const files = ["src/client/webrtc/video-codec.ts", "internal/app/mediaedge/source.go"];
  const lines = files.flatMap((f) => readFileSync(join(repo, f), "utf8").split(/\r?\n/)).slice(0, 420);
  const kw = /\b(import|export|from|const|let|function|return|if|else|for|of|new|type|interface|async|await|true|false|null|undefined|typeof|try|catch|func|package|var|struct|range|nil|go|defer)\b/g;
  const hl = (line) => {
    const s = escape(line);
    if (s.trimStart().startsWith("//")) return `<span class=c>${s}</span>`;
    return s.replace(/(&quot;.*?&quot;)/g, "<span class=s>$1</span>").replace(kw, "<span class=k>$1</span>")
      .replace(/\b(\d+)\b/g, "<span class=n>$1</span>");
  };
  const rows = lines.map((l, i) => `<div><i>${i + 1}</i>${hl(l) || "&nbsp;"}</div>`).join("");
  const tree = ["src", "  client", "    webrtc", "      video-codec.ts", "    media", "internal", "  app",
    "    mediaedge", "      source.go", "      engine.go", "native", "  capture", "docs"].join("<br>");
  return `<!doctype html><meta charset=utf-8><style>
body{margin:0;background:#1e1f22;color:#bcbec4;font:15px/22px Consolas,monospace}
.side{position:fixed;left:0;top:0;bottom:0;width:260px;background:#2b2d30;color:#9da0a8;font:13px/24px 'Segoe UI';padding:12px;white-space:pre}
main{margin-left:284px;white-space:pre;tab-size:4} i{display:inline-block;width:48px;color:#5c6068;font-style:normal;text-align:right;margin-right:18px}
.k{color:#cf8e6d}.s{color:#6aab73}.c{color:#7a7e85;font-style:italic}.n{color:#2aacb8}
</style><div class=side>${tree}</div><main>${rows}</main>`;
}

function docPage() {
  const md = ["docs/private/research/one-to-one-quality.zh-CN.md", "docs/private/README.md"]
    .flatMap((f) => readFileSync(join(repo, f), "utf8").split(/\r?\n/));
  const body = [];
  for (const line of md) {
    const t = escape(line).replace(/`([^`]+)`/g, "<code>$1</code>").replace(/\[([^\]]+)\]\([^)]+\)/g, "<a>$1</a>")
      .replace(/\*\*([^*]+)\*\*/g, "<b>$1</b>");
    const h = /^(#+)\s*(.*)$/.exec(t);
    if (h) body.push(`<h${h[1].length}>${h[2]}</h${h[1].length}>`);
    else if (line.startsWith("|")) {
      if (!/^[|\-\s]+$/.test(line)) {
        body.push(`<div class=tr>${t.replace(/^\||\|$/g, "").split("|").map((c) => `<span>${c.trim()}</span>`).join("")}</div>`);
      }
    } else if (line.trim()) body.push(`<p>${t}</p>`);
  }
  return `<!doctype html><meta charset=utf-8><style>
body{margin:0;background:#fff;color:#1f2328;font:16px/1.7 'Microsoft YaHei UI','Segoe UI',sans-serif}
article{width:980px;margin:0 auto;padding:32px 48px} h1,h2{border-bottom:1px solid #d1d9e0;padding-bottom:4px}
p{margin:6px 0} code{background:#eff1f3;padding:1px 5px;border-radius:4px;font:14px Consolas;color:#c4314b} a{color:#0969da}
.tr{display:flex;border:1px solid #d1d9e0;border-top:0;font-size:14px}.tr span{flex:1;padding:4px 8px;border-left:1px solid #d1d9e0}
</style><article>${body.join("")}</article>`;
}

async function prepareSources() {
  const pages = join(out, "pages");
  const src = join(out, "src");
  mkdirSync(pages, { recursive: true });
  mkdirSync(src, { recursive: true });
  for (const [name, html, height] of [["code", codePage(), 9400], ["doc", docPage(), 7200]]) {
    const png = join(pages, `${name}.png`);
    if (existsSync(png)) continue;
    writeFileSync(join(pages, `${name}.html`), html);
    await run(opt.browser, ["--headless=new", "--disable-gpu", "--hide-scrollbars", "--force-device-scale-factor=1",
      `--user-data-dir=${join(out, "browser-profile")}`, `--window-size=1920,${height}`, `--screenshot=${png}`,
      pathToFileURL(join(pages, `${name}.html`)).href], big);
  }
  const code = join(pages, "code.png");
  const doc = join(pages, "doc.png");
  const [photoA, photoB] = list(opt.photos);
  const lossless = ["-c:v", "libx264", "-qp", "0", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-frames:v", `${FRAMES}`];
  const still = (file) => ["-loop", "1", "-framerate", `${FPS}`, "-i", file];
  const zoom = "zoompan=z='1.6+0.5*sin(2*PI*on/240)':x='iw/2-(iw/zoom/2)+500*sin(2*PI*on/170)'"
    + `:y='ih/2-(ih/zoom/2)+300*cos(2*PI*on/210)':d=1:s=1280x720:fps=${FPS}`;
  const clips = {
    // 600 px/s smooth scroll under a fixed side bar
    code_scroll: [...still(code), "-vf", `crop=1920:1080:0:'min(n*10,ih-1080)',${TO_YUV}`],
    // one page-down (600 px) per second
    doc_pagejump: [...still(doc), "-vf", `crop=1920:1080:0:'floor(n/60)*600',${TO_YUV}`],
    // a 1100x700 code window dragged across a static document
    window_drag: [...still(doc), ...still(code), "-filter_complex",
      "[0]crop=1920:1080:0:1200[bg];[1]crop=1100:700:0:2400,pad=1104:704:2:2:0x3c3f41[w];"
      + `[bg][w]overlay=x='420+380*sin(2*PI*n/300)':y='190+160*sin(2*PI*n/200)',${TO_YUV}`],
    // a 1280x720 panning, zooming photo with grain inside a document; cut at 5 s
    mixed_video: [...still(doc), "-loop", "1", "-framerate", `${FPS}`, "-t", "5", "-i", photoA,
      "-loop", "1", "-framerate", `${FPS}`, "-t", "5", "-i", photoB, "-filter_complex",
      `[1]${zoom},trim=end_frame=300[v1];[2]${zoom},trim=end_frame=300[v2];`
      + "[v1][v2]concat=n=2,format=yuv444p,noise=alls=10:allf=t,format=rgb24[v];"
      + `[0]crop=1920:1080:0:2400[bg];[bg][v]overlay=320:250:shortest=1,${TO_YUV}`],
  };
  for (const name of list(opt.clips)) {
    const file = join(src, `${name}.mkv`);
    if (!existsSync(file)) await ff([...clips[name], ...lossless, file]);
  }
  return src;
}

// CBR encoders pad with filler NAL units (H.264 type 12, H.265 type 38) that
// WebRTC never sends; count only the remaining payload.
async function payloadSizes(file, enc) {
  const stripped = `${file}.payload.mkv`;
  await ff(["-i", file, "-c", "copy", "-bsf:v", `filter_units=remove_types=${enc.endsWith("hevc") ? 38 : 12}`, stripped]);
  const { stdout } = await run(ffprobe, ["-v", "error", "-select_streams", "v:0", "-show_entries",
    "packet=size", "-of", "csv=p=0", stripped], big);
  rmSync(stripped);
  return stdout.split(/\s+/).filter(Boolean).map(Number);
}

async function measure(clip, enc, mbps, src) {
  const stem = `${clip}.${enc}.${mbps}M`;
  const file = join(out, `${stem}.mkv`);
  const kbps = Math.round(mbps * 1000);
  await ff(["-i", join(src, `${clip}.mkv`), "-pix_fmt", "nv12", ...ENCODERS[enc](kbps), "-b:v", `${kbps}k`,
    "-g", `${GOP}`, "-bf", "0", "-an", file]);
  const sizes = await payloadSizes(file, enc);
  const log = `${stem}.vmaf.json`;
  await ff(["-i", file, "-i", join(src, `${clip}.mkv`), "-lavfi",
    `[0:v]setpts=PTS-STARTPTS,${TAGS}[d];[1:v]setpts=PTS-STARTPTS,${TAGS}[r];`
    + `[d][r]libvmaf=log_fmt=json:log_path=${log}:n_threads=5:feature=name=psnr|name=float_ssim`,
    "-f", "null", "-"], out);
  const vmaf = JSON.parse(readFileSync(join(out, log), "utf8"));
  rmSync(file);
  const p = vmaf.pooled_metrics;
  return {
    clip, encoder: enc, target_mbps: mbps, packets: sizes.length, frames_scored: vmaf.frames.length,
    actual_mbps: (sizes.reduce((a, b) => a + b, 0) * 8) / (FRAMES / FPS) / 1e6,
    max_frame_kb: Math.max(...sizes) / 1024,
    psnr_y: p.psnr_y.mean, ssim: p.float_ssim.mean, vmaf: p.vmaf.mean, vmaf_min: p.vmaf.min,
  };
}

async function bench() {
  const src = await prepareSources();
  const resultsFile = join(out, "results.json");
  const results = existsSync(resultsFile) ? JSON.parse(readFileSync(resultsFile, "utf8")) : [];
  const done = new Set(results.map((r) => `${r.clip}|${r.encoder}|${r.target_mbps}`));
  // One queue per clip: points of a clip run in order, clips run in parallel.
  const queues = list(opt.clips).map((clip) => list(opt.encoders).flatMap((enc) =>
    list(opt.rates).map(Number).filter((m) => !done.has(`${clip}|${enc}|${m}`)).map((m) => [clip, enc, m])));
  let next = 0;
  const worker = async () => {
    for (let q; (q = queues[next++]);) {
      for (const point of q) {
        const row = await measure(...point, src);
        results.push(row);
        writeFileSync(resultsFile, JSON.stringify(results, null, 1));
        console.error(`${row.clip} ${row.encoder} ${row.target_mbps}M -> ${row.actual_mbps.toFixed(2)} Mbps,`
          + ` PSNR-Y ${row.psnr_y.toFixed(2)}, VMAF ${row.vmaf.toFixed(2)}`);
      }
    }
  };
  await Promise.all(Array.from({ length: Number(opt.jobs) }, worker));
  return results;
}

// Equal-quality rate difference: log(actual rate) interpolated piecewise-linearly
// over quality on the overlapping interval below a saturation ceiling. Robust to
// CBR undershoot plateaus where the classic cubic Bjontegaard fit oscillates.
const CEIL = { psnr_y: 55, ssim_db: 30, vmaf: 98 };
const MIN_SPAN = { psnr_y: 0.5, ssim_db: 0.5, vmaf: 2 };
function curve(points) {
  const c = [];
  for (const [q, lr] of points.sort((a, b) => a[0] - b[0])) {
    if (!c.length || (q > c.at(-1)[0] && lr > c.at(-1)[1])) c.push([q, lr]);
  }
  return c;
}
function interp(c, q) {
  q = Math.min(Math.max(q, c[0][0]), c.at(-1)[0]);
  for (let i = 1; i < c.length; i++) {
    if (q <= c[i][0]) return c[i - 1][1] + ((c[i][1] - c[i - 1][1]) * (q - c[i - 1][0])) / (c[i][0] - c[i - 1][0]);
  }
  return c.at(-1)[1];
}
function bdRate(ref, test, metric) {
  const pick = (rows) => curve(rows.filter((r) => r[metric] <= CEIL[metric]).map((r) => [r[metric], Math.log(r.actual_mbps)]));
  const a = pick(ref);
  const b = pick(test);
  if (a.length < 2 || b.length < 2) return null;
  const lo = Math.max(a[0][0], b[0][0]);
  const hi = Math.min(a.at(-1)[0], b.at(-1)[0]);
  if (hi - lo < MIN_SPAN[metric]) return null;
  let sum = 0;
  for (let i = 0; i <= 200; i++) {
    const q = lo + ((hi - lo) * i) / 200;
    sum += interp(b, q) - interp(a, q);
  }
  return { pct: (Math.exp(sum / 201) - 1) * 100, lo, hi };
}

function report(rows) {
  for (const r of rows) r.ssim_db = -10 * Math.log10(Math.max(1e-9, 1 - r.ssim));
  const of = (clip, enc) => rows.filter((r) => r.clip === clip && r.encoder === enc).sort((a, b) => a.target_mbps - b.target_mbps);
  const clips = [...new Set(rows.map((r) => r.clip))].sort();
  const lines = ["## H.265 vs H.264 equal-quality rate (negative = H.265 needs less)", "",
    "| clip | path | PSNR-Y | SSIM (dB) | VMAF |", "| --- | --- | --- | --- | --- |"];
  for (const clip of clips) {
    for (const fam of ["mf", "nv"]) {
      const a = of(clip, `${fam}-h264`);
      const b = of(clip, `${fam}-hevc`);
      if (!a.length || !b.length) continue;
      const cells = ["psnr_y", "ssim_db", "vmaf"].map((m) => {
        const r = bdRate(a, b, m);
        return r ? `${r.pct >= 0 ? "+" : ""}${r.pct.toFixed(0)}% (${r.lo.toFixed(1)}–${r.hi.toFixed(1)})` : "n/a";
      });
      lines.push(`| ${clip} | ${fam} | ${cells.join(" | ")} |`);
    }
  }
  lines.push("", "## Points (target Mbps: actual Mbps / PSNR-Y / VMAF / max frame KB)", "");
  for (const clip of clips) {
    for (const enc of Object.keys(ENCODERS)) {
      const r = of(clip, enc);
      if (r.length) {
        lines.push(`- ${clip} ${enc}: ` + r.map((x) => `${x.target_mbps}: ${x.actual_mbps.toFixed(2)} / `
          + `${x.psnr_y.toFixed(1)} / ${x.vmaf.toFixed(1)} / ${x.max_frame_kb.toFixed(0)}`).join("; "));
      }
    }
  }
  return lines.join("\n");
}

mkdirSync(out, { recursive: true });
const rows = opt["report-only"] ? JSON.parse(readFileSync(join(out, "results.json"), "utf8")) : await bench();
const text = report(rows);
writeFileSync(join(out, "report.md"), `${text}\n`);
console.log(text);
