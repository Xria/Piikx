#!/usr/bin/env node
// Writes a 1920x1080 sRGB PNG of flat color patches for end-to-end color checks.
// Usage: node scripts/color-test-pattern.mjs [output.png]

import { mkdirSync, writeFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { deflateSync } from "node:zlib";

const root = resolve(dirname(fileURLToPath(import.meta.url)), "..");
const output = resolve(process.argv[2] ?? `${root}/docs/private/assets/color-test-1080p.png`);

const width = 1920;
const height = 1080;
const background = [100, 100, 100];
const rows = [
  // Primaries and secondaries.
  [[255, 0, 0], [0, 255, 0], [0, 0, 255], [0, 255, 255], [255, 0, 255], [255, 255, 0]],
  // Mid-saturation colors typical of game scenes.
  [[255, 128, 0], [0, 160, 140], [60, 170, 40], [40, 120, 220], [160, 0, 0], [255, 200, 160]],
  // Gray steps; 16/235 are the limited-range black and white points.
  [[0, 0, 0], [16, 16, 16], [32, 32, 32], [64, 64, 64], [128, 128, 128], [192, 192, 192], [235, 235, 235], [255, 255, 255]],
];

const glyphs = {
  "0": ["01110", "10001", "10011", "10101", "11001", "10001", "01110"],
  "1": ["00100", "01100", "00100", "00100", "00100", "00100", "01110"],
  "2": ["01110", "10001", "00001", "00010", "00100", "01000", "11111"],
  "3": ["11110", "00001", "00001", "01110", "00001", "00001", "11110"],
  "4": ["00010", "00110", "01010", "10010", "11111", "00010", "00010"],
  "5": ["11111", "10000", "11110", "00001", "00001", "10001", "01110"],
  "6": ["00110", "01000", "10000", "11110", "10001", "10001", "01110"],
  "7": ["11111", "00001", "00010", "00100", "01000", "01000", "01000"],
  "8": ["01110", "10001", "10001", "01110", "10001", "10001", "01110"],
  "9": ["01110", "10001", "10001", "01111", "00001", "00010", "01100"],
  " ": ["00000", "00000", "00000", "00000", "00000", "00000", "00000"],
};

const pixels = Buffer.alloc(width * height * 3);
const fill = (x, y, w, h, color) => {
  for (let row = y; row < y + h; row++)
    for (let column = x; column < x + w; column++) pixels.set(color, (row * width + column) * 3);
};

const scale = 4;
const advance = 6 * scale;
const text = (label, centerX, y) => {
  let x = Math.round(centerX - (label.length * advance - scale) / 2);
  for (const character of label) {
    glyphs[character].forEach((line, row) => {
      [...line].forEach((bit, column) => {
        if (bit === "1") fill(x + column * scale, y + row * scale, scale, scale, [255, 255, 255]);
      });
    });
    x += advance;
  }
};

fill(0, 0, width, height, background);
const margin = 40;
const gap = 20;
const patchHeight = 250;
const rowPitch = 330;
rows.forEach((colors, index) => {
  const patchWidth = Math.floor((width - 2 * margin - (colors.length - 1) * gap) / colors.length);
  const start = Math.floor((width - colors.length * patchWidth - (colors.length - 1) * gap) / 2);
  const y = 50 + index * rowPitch;
  colors.forEach((color, column) => {
    const x = start + column * (patchWidth + gap);
    fill(x, y, patchWidth, patchHeight, color);
    const gray = color[0] === color[1] && color[1] === color[2];
    text(gray ? String(color[0]) : color.join(" "), x + patchWidth / 2, y + patchHeight + 12);
  });
});

const crcTable = Array.from({ length: 256 }, (_, n) => {
  let c = n;
  for (let k = 0; k < 8; k++) c = c & 1 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
  return c >>> 0;
});
const crc32 = (bytes) => {
  let c = 0xffffffff;
  for (const byte of bytes) c = crcTable[(c ^ byte) & 0xff] ^ (c >>> 8);
  return (c ^ 0xffffffff) >>> 0;
};
const chunk = (type, data) => {
  const body = Buffer.concat([Buffer.from(type, "ascii"), data]);
  const length = Buffer.alloc(4);
  length.writeUInt32BE(data.length);
  const crc = Buffer.alloc(4);
  crc.writeUInt32BE(crc32(body));
  return Buffer.concat([length, body, crc]);
};

const header = Buffer.alloc(13);
header.writeUInt32BE(width, 0);
header.writeUInt32BE(height, 4);
header.set([8, 2, 0, 0, 0], 8); // 8-bit truecolor RGB, no interlace.
const scanlines = Buffer.alloc(height * (width * 3 + 1));
for (let row = 0; row < height; row++)
  pixels.copy(scanlines, row * (width * 3 + 1) + 1, row * width * 3, (row + 1) * width * 3);

mkdirSync(dirname(output), { recursive: true });
writeFileSync(output, Buffer.concat([
  Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]),
  chunk("IHDR", header),
  chunk("sRGB", Buffer.from([0])), // Declares sRGB; no gamma or ICC chunks to reinterpret values.
  chunk("IDAT", deflateSync(scanlines, { level: 9 })),
  chunk("IEND", Buffer.alloc(0)),
]));
console.log(`Wrote ${output}`);
