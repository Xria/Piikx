import { z } from "zod";
import { sanitizeScreenshotFilenamePart } from "./video-screenshot";

// A debug clip records the frames a Viewer's <video> actually presents, at the
// local time each one was presented, so stalls and dropped frames survive into
// the file. The file goes to the Host over one temporary direct data channel.

export const DEBUG_CLIP_CHANNEL = "piik-debug-clip";
export const MAX_DEBUG_CLIP_BYTES = 96 * 1024 * 1024;
/**
 * Both ends give up this long after the recording should have ended. A 15 s
 * clip at 25 Mbps is about 47 MB, which a data channel sends in 20–40 s.
 */
export const DEBUG_CLIP_TRANSFER_MS = 90_000;
const CHUNK_BYTES = 64 * 1024;
const MAX_BUFFERED_BYTES = 4 * 1024 * 1024;

// Chrome's H.264 recorder dropped 0.4–0.8 s of frames just after it started,
// with or without a GPU encoder, which would show as a stall the Viewer never
// saw. VP8 kept every presented frame. MP4 remains for Safari.
const CLIP_MIME_TYPES = [
  "video/webm;codecs=vp8,opus",
  "video/webm;codecs=vp8",
  "video/webm",
  "video/mp4;codecs=avc1,opus",
  "video/mp4;codecs=avc1,mp4a.40.2",
  "video/mp4;codecs=avc1",
  "video/mp4",
] as const;

const clipHeaderSchema = z.object({
  mimeType: z.string().regex(/^video\/(?:mp4|webm)(?:;[ -~]{0,96})?$/),
  bytes: z.number().int().min(1).max(MAX_DEBUG_CLIP_BYTES),
  width: z.number().int().min(1).max(16_384),
  height: z.number().int().min(1).max(16_384),
  // Sanity bounds only: a hidden Viewer page may stop its recorder late.
  durationMs: z.number().min(0).max(600_000),
  frames: z.number().int().min(0).max(1_000_000),
  bitsPerSecond: z.number().int().min(1).max(100_000_000),
  codec: z.string().regex(/^video\/[A-Za-z0-9.+-]{1,32}$/).optional(),
  route: z.enum(["p2p", "sfu", "agora"]).optional(),
}).strict();
export type DebugClipHeader = z.infer<typeof clipHeaderSchema>;

export function pickClipMimeType(
  isTypeSupported: (type: string) => boolean = type => MediaRecorder.isTypeSupported(type),
): string | null {
  return CLIP_MIME_TYPES.find(type => isTypeSupported(type)) ?? null;
}

/** The recorder needs canvas capture, presented-frame callbacks and a container. */
export function clipRecorderMimeType(): string | null {
  if (typeof MediaRecorder !== "function" || typeof HTMLCanvasElement === "undefined" ||
    typeof HTMLCanvasElement.prototype.captureStream !== "function" || typeof HTMLVideoElement === "undefined" ||
    typeof HTMLVideoElement.prototype.requestVideoFrameCallback !== "function") return null;
  return pickClipMimeType();
}

/** Record at the received bitrate so the second encode adds little blur of its own. */
export function clipBitsPerSecond(receivedKbps: number | null | undefined): number {
  const received = receivedKbps && receivedKbps > 0 ? receivedKbps * 1_000 : 8_000_000;
  return Math.round(Math.min(25_000_000, Math.max(2_000_000, received)));
}

export interface RecordedClip {
  blob: Blob;
  mimeType: string;
  width: number;
  height: number;
  durationMs: number;
  frames: number;
}

/**
 * Redraws each frame the video presents into a fixed-size canvas and records
 * it with the element's audio. Leaves the playback tracks untouched.
 */
export function recordPresentedVideo(video: HTMLVideoElement, { seconds, mimeType, videoBitsPerSecond, signal }: {
  seconds: number;
  mimeType: string;
  videoBitsPerSecond: number;
  signal: AbortSignal;
}): Promise<RecordedClip> {
  return new Promise((resolve, reject) => {
    const { videoWidth: width, videoHeight: height } = video;
    const canvas = document.createElement("canvas");
    canvas.width = width;
    canvas.height = height;
    const context = canvas.getContext("2d", { alpha: false });
    const track = canvas.captureStream(0).getVideoTracks()[0] as CanvasCaptureMediaStreamTrack | undefined;
    if (!context || !track) {
      track?.stop();
      reject(new Error("Canvas capture is unavailable"));
      return;
    }
    const audio = video.srcObject instanceof MediaStream ? video.srcObject.getAudioTracks() : [];
    let recorder: MediaRecorder;
    try {
      recorder = new MediaRecorder(new MediaStream([track, ...audio]), {
        mimeType, videoBitsPerSecond, audioBitsPerSecond: 128_000,
      });
    } catch (error) {
      track.stop();
      reject(error);
      return;
    }

    const chunks: Blob[] = [];
    let frames = 0;
    let frameRequest = 0;
    let startedAt = 0;
    let settled = false;
    const timer = window.setTimeout(() => stop(), seconds * 1_000);
    function draw() {
      context!.drawImage(video, 0, 0, width, height);
      track!.requestFrame();
      frames++;
    }
    function onFrame() {
      draw();
      frameRequest = video.requestVideoFrameCallback(onFrame);
    }
    function stop() {
      if (recorder.state !== "inactive") recorder.stop();
    }
    function settle(error?: unknown) {
      if (settled) return;
      settled = true;
      window.clearTimeout(timer);
      video.cancelVideoFrameCallback(frameRequest);
      signal.removeEventListener("abort", stop);
      track!.stop();
      if (error !== undefined || signal.aborted) {
        reject(error ?? signal.reason);
        return;
      }
      const type = recorder.mimeType || mimeType;
      resolve({ blob: new Blob(chunks, { type }), mimeType: type, width, height,
        durationMs: performance.now() - startedAt, frames });
    }
    recorder.addEventListener("dataavailable", ({ data }) => { if (data.size > 0) chunks.push(data); });
    recorder.addEventListener("stop", () => settle());
    recorder.addEventListener("error", event => {
      settle((event as Event & { error?: unknown }).error ?? new Error("Recording failed"));
      stop();
    });
    signal.addEventListener("abort", stop, { once: true });
    try {
      recorder.start(1_000);
      startedAt = performance.now();
      // Begin with the frame on screen now; later frames arrive as presented.
      draw();
      frameRequest = video.requestVideoFrameCallback(onFrame);
    } catch (error) {
      settle(error);
    }
  });
}

function channelEvent(channel: RTCDataChannel, type: "open" | "close" | "bufferedamountlow", signal: AbortSignal,
  connection?: RTCPeerConnection): Promise<void> {
  return new Promise((resolve, reject) => {
    const done = (error?: unknown) => {
      channel.removeEventListener(type, onEvent);
      channel.removeEventListener("close", onClose);
      connection?.removeEventListener("connectionstatechange", onState);
      signal.removeEventListener("abort", onAbort);
      if (error === undefined) resolve();
      else reject(error);
    };
    const onEvent = () => done();
    const onClose = () => done(type === "close" ? undefined : new Error("Clip channel closed"));
    const onState = () => {
      if (connection?.connectionState === "failed" || connection?.connectionState === "closed") {
        done(new Error("Clip connection failed"));
      }
    };
    const onAbort = () => done(signal.reason);
    if (signal.aborted) {
      onAbort();
      return;
    }
    channel.addEventListener(type, onEvent);
    channel.addEventListener("close", onClose);
    connection?.addEventListener("connectionstatechange", onState);
    signal.addEventListener("abort", onAbort);
    onState();
  });
}

export async function waitForClipChannel(channel: RTCDataChannel, connection: RTCPeerConnection, signal: AbortSignal) {
  if (channel.readyState !== "open") await channelEvent(channel, "open", signal, connection);
}

/** Sends the header and file, then waits until the Host closes the channel on receipt. */
export async function sendClip(channel: RTCDataChannel, header: DebugClipHeader, blob: Blob, signal: AbortSignal) {
  const closed = channel.readyState === "closed" ? Promise.resolve() : channelEvent(channel, "close", signal);
  closed.catch(() => {});
  channel.bufferedAmountLowThreshold = MAX_BUFFERED_BYTES / 4;
  channel.send(JSON.stringify(header));
  for (let offset = 0; offset < blob.size; offset += CHUNK_BYTES) {
    signal.throwIfAborted();
    if (channel.bufferedAmount > MAX_BUFFERED_BYTES) await channelEvent(channel, "bufferedamountlow", signal);
    channel.send(await blob.slice(offset, offset + CHUNK_BYTES).arrayBuffer());
  }
  await closed;
}

/** Collects one clip and closes the channel once every announced byte arrived. */
export function receiveClip(channel: RTCDataChannel, { signal, onHeader, onProgress }: {
  signal: AbortSignal;
  onHeader: (header: DebugClipHeader) => void;
  onProgress: (receivedBytes: number) => void;
}): Promise<{ header: DebugClipHeader; blob: Blob }> {
  channel.binaryType = "arraybuffer";
  return new Promise((resolve, reject) => {
    let header: DebugClipHeader | null = null;
    const chunks: ArrayBuffer[] = [];
    let received = 0;
    const done = (error?: unknown) => {
      channel.removeEventListener("message", onMessage);
      channel.removeEventListener("close", onClose);
      signal.removeEventListener("abort", onAbort);
      channel.close();
      if (error !== undefined || !header) reject(error ?? new Error("Clip channel closed"));
      else resolve({ header, blob: new Blob(chunks, { type: header.mimeType }) });
    };
    function onMessage({ data }: MessageEvent) {
      if (!header) {
        let parsed: DebugClipHeader | undefined;
        try {
          parsed = typeof data === "string" ? clipHeaderSchema.parse(JSON.parse(data)) : undefined;
        } catch {
          parsed = undefined;
        }
        if (!parsed) {
          done(new Error("Invalid clip header"));
          return;
        }
        header = parsed;
        onHeader(header);
        return;
      }
      if (!(data instanceof ArrayBuffer) || received + data.byteLength > header.bytes) {
        done(new Error("Unexpected clip data"));
        return;
      }
      chunks.push(data);
      received += data.byteLength;
      onProgress(received);
      if (received === header.bytes) done();
    }
    const onClose = () => done(new Error("Clip channel closed before the file arrived"));
    const onAbort = () => done(signal.reason);
    if (signal.aborted) {
      onAbort();
      return;
    }
    channel.addEventListener("message", onMessage);
    channel.addEventListener("close", onClose);
    signal.addEventListener("abort", onAbort);
  });
}

export function buildClipFilename({ timestamp, roomId, displayName, peerId, header, seconds }: {
  timestamp: string;
  roomId: string;
  displayName: string;
  peerId: string;
  header: Pick<DebugClipHeader, "width" | "height" | "mimeType" | "codec" | "route">;
  seconds: number;
}): string {
  const viewer = sanitizeScreenshotFilenamePart(displayName);
  const peerSuffix = sanitizeScreenshotFilenamePart(peerId, "").slice(0, 8);
  const codec = header.codec?.replace(/^video\//i, "").toLowerCase();
  const extension = header.mimeType.startsWith("video/mp4") ? "mp4" : "webm";
  const parts = ["clip", viewer, peerSuffix, `${header.width}x${header.height}`, codec, header.route, `${seconds}s`];
  return `piik-${timestamp}-r${roomId}-${parts.filter(Boolean).join("-")}.${extension}`;
}
