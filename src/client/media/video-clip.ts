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
const MAX_QUEUED_CLIP_FRAMES = 60;
const MICROSECONDS_PER_SECOND = 1_000_000;
const KEYFRAME_INTERVAL_US = 2_000_000;
const AUDIO_BITRATE = 128_000;

// H.264 level limits (macroblocks per picture, bits per second, level in hex).
// Same selection as Mediabunny's AVC table, starting at the clip bitrate floor.
const AVC_LEVEL_LIMITS = [
  [396, 2_000_000, "14"],
  [792, 4_000_000, "15"],
  [1620, 4_000_000, "16"],
  [1620, 10_000_000, "1e"],
  [3600, 14_000_000, "1f"],
  [5120, 20_000_000, "20"],
  [8192, 20_000_000, "28"],
  [8192, 50_000_000, "29"],
  [8704, 50_000_000, "2a"],
  [22080, 135_000_000, "32"],
  [36864, 240_000_000, "33"],
  [139264, 240_000_000, "3c"],
] as const;

const clipHeaderSchema = z.object({
  mimeType: z.string().regex(/^video\/mp4(?:;[ -~]{0,96})?$/),
  bytes: z.number().int().min(1).max(MAX_DEBUG_CLIP_BYTES),
  width: z.number().int().min(1).max(16_384),
  height: z.number().int().min(1).max(16_384),
  // Sanity bounds for the peer-provided recording metadata.
  durationMs: z.number().min(0).max(600_000),
  frames: z.number().int().min(0).max(1_000_000),
  bitsPerSecond: z.number().int().min(1).max(100_000_000),
  codec: z.string().regex(/^video\/[A-Za-z0-9.+-]{1,32}$/).optional(),
  route: z.enum(["p2p", "sfu", "agora"]).optional(),
}).strict();
export type DebugClipHeader = z.infer<typeof clipHeaderSchema>;

export function clipRecorderSupported(): boolean {
  return typeof VideoEncoder === "function" && typeof VideoFrame === "function" &&
    typeof HTMLCanvasElement !== "undefined" && typeof HTMLVideoElement !== "undefined" &&
    typeof HTMLVideoElement.prototype.requestVideoFrameCallback === "function";
}

export async function pickClipEncoderConfig(videoWidth: number, videoHeight: number, bitrate: number,
  isConfigSupported = (config: VideoEncoderConfig) => VideoEncoder.isConfigSupported(config),
): Promise<VideoEncoderConfig | null> {
  const width = Math.ceil(videoWidth / 2) * 2;
  const height = Math.ceil(videoHeight / 2) * 2;
  const macroblocks = Math.ceil(width / 16) * Math.ceil(height / 16);
  const level = AVC_LEVEL_LIMITS.find(([maxMacroblocks, maxBitrate]) =>
    macroblocks <= maxMacroblocks && bitrate <= maxBitrate)?.[2];
  if (!level) return null;

  // Match Mediabunny's WebKit detection and prefer Constrained Baseline there
  // because other AVC profiles can stall (WebKit/WebKit#74602).
  const isWebKit = typeof navigator !== "undefined" && (/apple/i.test(navigator.vendor) ||
    (/AppleWebKit/.test(navigator.userAgent) && !/Chrome/.test(navigator.userAgent)) ||
    /\b(iPad|iPhone|iPod)\b/.test(navigator.userAgent));
  const profiles = isWebKit ? ["4240", "6400", "4d00"] : ["6400", "4d00", "4240"];
  for (const hardwareAcceleration of ["prefer-hardware", "no-preference"] as const) {
    for (const profile of profiles) {
      const config: VideoEncoderConfig = {
        codec: `avc1.${profile}${level}`, width, height, bitrate, hardwareAcceleration, avc: { format: "avc" },
      };
      if ((await isConfigSupported(config)).supported) return config;
    }
  }
  return null;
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
export async function recordPresentedVideo(video: HTMLVideoElement, { seconds, config, signal }: {
  seconds: number;
  config: VideoEncoderConfig;
  signal: AbortSignal;
}): Promise<RecordedClip> {
  signal.throwIfAborted();
  const {
    Output, Mp4OutputFormat, BufferTarget, EncodedVideoPacketSource, EncodedPacket,
    MediaStreamAudioTrackSource, getFirstEncodableAudioCodec,
  } = await import("mediabunny");
  signal.throwIfAborted();

  const { width, height } = config;
  const canvas = document.createElement("canvas");
  canvas.width = width;
  canvas.height = height;
  const context = canvas.getContext("2d", { alpha: false });
  if (!context) throw new Error("Canvas capture is unavailable");
  const copyPicture = (timestamp: number) => {
    context.drawImage(video, 0, 0, width, height);
    return new VideoFrame(canvas, { timestamp });
  };

  const audioTracks = video.srcObject instanceof MediaStream ? video.srcObject.getAudioTracks() : [];
  const audioSources = (await Promise.all(audioTracks.map(async track => {
    const { channelCount, sampleRate } = track.getSettings();
    const codec = await getFirstEncodableAudioCodec(["aac", "opus"], {
      numberOfChannels: channelCount, sampleRate, bitrate: AUDIO_BITRATE,
    });
    return codec ? new MediaStreamAudioTrackSource(track, { codec, bitrate: AUDIO_BITRATE }) : null;
  }))).filter(source => source !== null);
  signal.throwIfAborted();

  const target = new BufferTarget();
  const output = new Output({ format: new Mp4OutputFormat({ fastStart: "in-memory" }), target });
  const videoSource = new EncodedVideoPacketSource("avc");
  // For MP4, Mediabunny uses this value as the track timescale. Preserve
  // variable frame timing at microsecond precision, including adjacent ticks.
  output.addVideoTrack(videoSource, { frameRate: MICROSECONDS_PER_SECOND });

  let fail!: (error: unknown) => void;
  const failure = new Promise<never>((_, reject) => { fail = reject; });
  const onAbort = () => fail(signal.reason);
  let pending: VideoFrame | null = null;
  let frameRequest = 0;
  let timer = 0;
  let frames = 0;
  let lastKeyframe = -KEYFRAME_INTERVAL_US;
  let warmingUp = true;
  let warmupMeta: EncodedVideoChunkMetadata | undefined;
  const durations = new Map<number, number>();
  let lastWrite = Promise.resolve();
  const encoder = new VideoEncoder({
    output(chunk, meta) {
      if (warmingUp) {
        warmupMeta = meta;
        return;
      }
      try {
        const duration = durations.get(chunk.timestamp);
        if (duration === undefined) throw new Error("Clip encoder returned an unexpected frame timestamp");
        durations.delete(chunk.timestamp);
        const bytes = new Uint8Array(chunk.byteLength);
        chunk.copyTo(bytes);
        const packet = new EncodedPacket(bytes, chunk.type,
          chunk.timestamp / MICROSECONDS_PER_SECOND, duration / MICROSECONDS_PER_SECOND);
        // Mediabunny serializes adds in decode order. Waiting for the last add
        // drains all preceding writes to the in-memory muxer.
        lastWrite = videoSource.add(packet, meta?.decoderConfig ? meta : warmupMeta).catch(fail);
        warmupMeta = undefined;
      } catch (error) {
        fail(error);
      }
    },
    error: fail,
  });

  function encodePending(nextTimestamp: number) {
    if (!pending) return;
    if (encoder.encodeQueueSize >= MAX_QUEUED_CLIP_FRAMES || durations.size >= MAX_QUEUED_CLIP_FRAMES) {
      throw new Error(`Clip encoder fell behind (${MAX_QUEUED_CLIP_FRAMES} frames awaiting encoding)`);
    }
    const timestamp = pending.timestamp;
    const duration = nextTimestamp - timestamp;
    const keyFrame = timestamp - lastKeyframe >= KEYFRAME_INTERVAL_US;
    const frame = new VideoFrame(pending, { timestamp, duration });
    try {
      durations.set(timestamp, duration);
      encoder.encode(frame, { keyFrame });
      if (keyFrame) lastKeyframe = timestamp;
      frames++;
    } finally {
      frame.close();
      pending.close();
      pending = null;
    }
  }

  const durationMs = seconds * 1_000;
  const endTimestamp = Math.round(durationMs * 1_000);
  signal.addEventListener("abort", onAbort, { once: true });
  try {
    for (const source of audioSources) {
      void source.errorPromise.catch(fail);
      output.addAudioTrack(source);
    }
    encoder.configure(config);
    const warmup = copyPicture(0);
    try {
      encoder.encode(warmup, { keyFrame: true });
    } finally {
      warmup.close();
    }
    await Promise.race([encoder.flush(), failure]);
    warmingUp = false;

    await Promise.race([output.start(), failure]);
    const startedAt = performance.now();
    pending = copyPicture(0);
    await Promise.race([new Promise<void>(resolve => {
      function onFrame(_now: DOMHighResTimeStamp, metadata: VideoFrameCallbackMetadata) {
        const timestamp = Math.max(pending!.timestamp + 1, Math.round((metadata.expectedDisplayTime - startedAt) * 1_000));
        if (timestamp >= endTimestamp) return;
        try {
          encodePending(timestamp);
          pending = copyPicture(timestamp);
          frameRequest = video.requestVideoFrameCallback(onFrame);
        } catch (error) {
          fail(error);
        }
      }
      frameRequest = video.requestVideoFrameCallback(onFrame);
      timer = window.setTimeout(resolve, Math.ceil(startedAt + durationMs - performance.now()));
    }), failure]);

    video.cancelVideoFrameCallback(frameRequest);
    for (const source of audioSources) source.pause();
    encodePending(endTimestamp);
    await Promise.race([encoder.flush(), failure]);
    await Promise.race([lastWrite, failure]);
    if (durations.size > 0) throw new Error(`Clip encoder did not return ${durations.size} frames`);
    await Promise.race([output.finalize(), failure]);
    const mimeType = await Promise.race([output.getMimeType(), failure]);
    if (!target.buffer) throw new Error("Clip output is empty");
    return { blob: new Blob([target.buffer], { type: mimeType }), mimeType, width, height, durationMs, frames };
  } finally {
    window.clearTimeout(timer);
    video.cancelVideoFrameCallback(frameRequest);
    signal.removeEventListener("abort", onAbort);
    if (encoder.state !== "closed") encoder.close();
    pending?.close();
    if (output.state !== "finalized") await output.cancel();
  }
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
  header: Pick<DebugClipHeader, "width" | "height" | "codec" | "route">;
  seconds: number;
}): string {
  const viewer = sanitizeScreenshotFilenamePart(displayName);
  const peerSuffix = sanitizeScreenshotFilenamePart(peerId, "").slice(0, 8);
  const codec = header.codec?.replace(/^video\//i, "").toLowerCase();
  const parts = ["clip", viewer, peerSuffix, `${header.width}x${header.height}`, codec, header.route, `${seconds}s`];
  return `piik-${timestamp}-r${roomId}-${parts.filter(Boolean).join("-")}.mp4`;
}
