import type { ServerMessage } from "../../shared/protocol";

type ScreenshotReady = Extract<ServerMessage, { type: "debug-screenshot-ready" }>;
type DebugScreenshotColorSpace = NonNullable<ScreenshotReady["colorSpace"]>;

export interface VideoFramePng {
  blob: Blob;
  width: number;
  height: number;
  colorSpace?: DebugScreenshotColorSpace;
}

export function hasScreenshotFrame(video: HTMLVideoElement | null): video is HTMLVideoElement {
  return video !== null && video.readyState >= HTMLMediaElement.HAVE_CURRENT_DATA &&
    video.videoWidth > 0 && video.videoHeight > 0;
}

function readVideoColorSpace(video: HTMLVideoElement): DebugScreenshotColorSpace | undefined {
  if (typeof VideoFrame !== "function") return undefined;
  try {
    const frame = new VideoFrame(video);
    try {
      const { primaries, transfer, matrix, fullRange } = frame.colorSpace;
      if (primaries == null && transfer == null && matrix == null && fullRange == null) return undefined;
      return {
        ...(primaries != null ? { primaries } : {}),
        ...(transfer != null ? { transfer } : {}),
        ...(matrix != null ? { matrix } : {}),
        ...(fullRange != null ? { fullRange } : {}),
      };
    } finally {
      frame.close();
    }
  } catch {
    return undefined;
  }
}

export async function captureVideoFramePng(video: HTMLVideoElement): Promise<VideoFramePng | null> {
  if (!hasScreenshotFrame(video)) return null;
  const { videoWidth: width, videoHeight: height } = video;
  try {
    const canvas = document.createElement("canvas");
    canvas.width = width;
    canvas.height = height;
    let context: CanvasRenderingContext2D | null = null;
    try {
      context = canvas.getContext("2d", { colorSpace: "srgb" });
    } catch {
      // Older implementations can reject the colorSpace option.
    }
    context ??= canvas.getContext("2d");
    if (!context) return null;

    context.drawImage(video, 0, 0, width, height);
    const colorSpace = readVideoColorSpace(video);
    const blob = await new Promise<Blob | null>(resolve => canvas.toBlob(resolve, "image/png"));
    return blob ? { blob, width, height, colorSpace } : null;
  } catch {
    return null;
  }
}

const PNG_SIGNATURE = [0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a];

export async function isPngBlob(blob: Blob): Promise<boolean> {
  const bytes = new Uint8Array(await blob.slice(0, PNG_SIGNATURE.length).arrayBuffer());
  return PNG_SIGNATURE.every((byte, index) => bytes[index] === byte);
}

export function formatScreenshotBatchTimestamp(date = new Date()): string {
  const pad = (value: number) => String(value).padStart(2, "0");
  const year = String(date.getFullYear()).padStart(4, "0");
  return `${year}${pad(date.getMonth() + 1)}${pad(date.getDate())}-${pad(date.getHours())}${pad(date.getMinutes())}${pad(date.getSeconds())}`;
}

export function sanitizeScreenshotFilenamePart(value: string, fallback = "viewer"): string {
  const clean = (part: string) => part.replace(/[^\p{L}\p{M}\p{N}\s_-]/gu, "").replace(/\s+/g, " ").trim();
  return clean(value) || clean(fallback);
}

type ScreenshotFilename = {
  timestamp: string;
  roomId: string;
  width: number;
  height: number;
} & (
  | { kind: "host-source"; source: "sdr" | "hdr" | "browser" }
  | { kind: "host-preview" }
  | { kind: "viewer"; nativeCapture: boolean; displayName: string; peerId?: string;
    codec?: ScreenshotReady["codec"]; route?: ScreenshotReady["route"] }
);

export function buildScreenshotFilename(screenshot: ScreenshotFilename): string {
  const { timestamp, roomId, width, height } = screenshot;
  const prefix = `piik-${timestamp}-r${roomId}-`;
  const size = `${width}x${height}`;
  if (screenshot.kind === "host-source") return `${prefix}1-host-source-${size}-${screenshot.source}.png`;
  if (screenshot.kind === "host-preview") return `${prefix}2-host-preview-${size}.png`;

  const index = screenshot.nativeCapture ? 3 : 2;
  const viewer = sanitizeScreenshotFilenamePart(screenshot.displayName);
  const peerSuffix = screenshot.peerId ? sanitizeScreenshotFilenamePart(screenshot.peerId, "").slice(0, 8) : "";
  const codec = screenshot.codec?.replace(/^video\//i, "").toLowerCase();
  const parts = [index, "viewer", viewer, peerSuffix, size, codec, screenshot.route];
  return `${prefix}${parts.filter(Boolean).join("-")}.png`;
}

export async function fetchDebugScreenshotPng(
  url: string,
  token: string,
  signal?: AbortSignal,
  targetAddressSpace?: "loopback",
): Promise<Blob> {
  const init = {
    headers: { Authorization: `Bearer ${token}` },
    redirect: "error",
    signal,
    ...(targetAddressSpace ? { targetAddressSpace } : {}),
  } satisfies RequestInit & { targetAddressSpace?: "loopback" };

  let blob: Blob;
  for (let attempt = 0; ; attempt++) {
    signal?.throwIfAborted();
    try {
      const response = await fetch(url, { ...init, method: "GET" });
      if (!response.ok) throw new Error(`Screenshot download failed (${response.status})`);
      blob = await response.blob();
      if (!await isPngBlob(blob)) throw new Error("Screenshot download is not a PNG");
      break;
    } catch (error) {
      if (attempt === 1 || signal?.aborted) throw error;
    }
  }

  await fetch(url, { ...init, method: "DELETE" }).catch(() => {});
  return blob;
}
