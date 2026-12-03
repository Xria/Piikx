import { debugError } from "../lib/debug";
import { debugTrack } from "../lib/debug-webrtc";

type FrameTrack = MediaStreamTrack & { writable: WritableStream<VideoFrame> };
type FrameAPIs = {
  MediaStreamTrackProcessor?: new (options: { track: MediaStreamTrack; maxBufferSize: number }) => {
    readable: ReadableStream<VideoFrame>;
  };
  MediaStreamTrackGenerator?: new (options: { kind: "video" }) => FrameTrack;
};
/** Frames the isolation pipe took from its Processor and handed to its Generator. */
export interface SenderFramePipeCounts { read: number; written: number }
const inputs = new WeakMap<MediaStreamTrack, {
  track: MediaStreamTrack; abort: AbortController; counts: SenderFramePipeCounts;
}>();

export function supportsFrameOrientationNormalization(): boolean {
  const api = globalThis as typeof globalThis & FrameAPIs;
  return typeof api.MediaStreamTrackProcessor === "function" && typeof api.MediaStreamTrackGenerator === "function" &&
    typeof VideoFrame === "function" && "rotation" in VideoFrame.prototype && "flip" in VideoFrame.prototype &&
    typeof createImageBitmap === "function";
}

/** The sender owns this track, including its optional display-capture input. */
export function cloneSenderVideoTrack(
  source: MediaStreamTrack,
  onEnded: (track: MediaStreamTrack) => void,
  { normalizeOrientation = false }: { normalizeOrientation?: boolean } = {},
): MediaStreamTrack {
  if (normalizeOrientation && !supportsFrameOrientationNormalization()) throw new Error("Frame orientation normalization unavailable");
  const input = source.clone();
  input.contentHint = source.contentHint || "motion";
  input.enabled = source.enabled;
  const { MediaStreamTrackProcessor: Processor, MediaStreamTrackGenerator: Generator } = globalThis as typeof globalThis & FrameAPIs;
  if (!Processor || !Generator || (!normalizeOrientation && !source.getSettings().displaySurface) || input.readyState !== "live") return input;

  let output: FrameTrack | undefined;
  let readable: ReadableStream<VideoFrame> | undefined;
  try {
    output = new Generator({ kind: "video" });
    readable = new Processor({ track: input, maxBufferSize: 1 }).readable;
  } catch (error) {
    output?.stop();
    if (normalizeOrientation) { input.stop(); throw error; }
    debugError("capture", "sender-frame-isolation-unavailable", error);
    return input;
  }
  // Chromium forwards an encoder's soft pixel target as a capture hard limit.
  // Isolate capture from sender adaptation; shared encoders also normalize
  // orientation before their encoded frames cross CVO capabilities.
  const abort = new AbortController();
  const track = output;
  const frames = readable;
  input.enabled = true;
  track.contentHint = input.contentHint;
  track.enabled = source.enabled;
  const counts: SenderFramePipeCounts = { read: 0, written: 0 };
  inputs.set(track, { track: input, abort, counts });
  void applySenderCaptureConstraints(track, input.getConstraints())
    .then(() => frames.pipeThrough(new TransformStream<VideoFrame, VideoFrame>({
      // Counting shares the transform orientation already needs. Comparing
      // input-track delivery with reads shows Processor drops on a busy page.
      async transform(frame, controller) {
        counts.read++;
        const oriented = frame as VideoFrame & { readonly rotation?: number; readonly flip?: boolean };
        if (!normalizeOrientation || (!oriented.rotation && !oriented.flip)) {
          controller.enqueue(frame);
          counts.written++;
          return;
        }
        let bitmap: ImageBitmap | undefined;
        try {
          // VideoFrame display dimensions already include quarter-turn rotation.
          bitmap = await createImageBitmap(frame, {
            resizeWidth: frame.displayWidth, resizeHeight: frame.displayHeight,
          });
          const next = new VideoFrame(bitmap, { timestamp: frame.timestamp, ...(frame.duration === null ? {} : { duration: frame.duration }) });
          try { controller.enqueue(next); } catch (error) { next.close(); throw error; }
          counts.written++;
        } finally { bitmap?.close(); frame.close(); }
      },
    }), { signal: abort.signal }).pipeTo(track.writable, { signal: abort.signal }))
    .catch((error) => {
      if (!abort.signal.aborted) debugError("capture", "sender-frame-isolation-failed", error);
    }).finally(() => {
      inputs.delete(track);
      // Also cancel when initial constraints failed before pipeTo acquired a reader.
      void frames.cancel().catch(() => undefined);
      input.stop();
      track.stop();
      if (!abort.signal.aborted) onEnded(track);
    });
  return track;
}

/** Pipe counters of an isolated sender track; null when it has no isolation pipe. */
export function senderFramePipe(track: MediaStreamTrack): SenderFramePipeCounts | null {
  const counts = inputs.get(track)?.counts;
  return counts ? { ...counts } : null;
}

/** Diagnostic sample of a sender's capture input and its isolation pipe. */
export function debugSenderInput(track: MediaStreamTrack, details: object): void {
  const pipe = senderFramePipe(track);
  debugTrack(senderCaptureTrack(track), {
    ...details, role: "sender-input", senderTrackId: track.id, ...(pipe ? { framePipe: pipe } : {}),
  });
}

/** Capture settings belong to the input, before sender-owned adaptation. */
export function senderCaptureTrack(track: MediaStreamTrack): MediaStreamTrack {
  return inputs.get(track)?.track ?? track;
}

export function applySenderCaptureConstraints(track: MediaStreamTrack, constraints: MediaTrackConstraints): Promise<void> {
  const input = inputs.get(track)?.track;
  if (!input) return track.applyConstraints(constraints);
  if (!input.getSettings().displaySurface) return input.applyConstraints(constraints);
  const rate = constraints.frameRate;
  // A Processor does not request idle refresh frames as an RTC sender does.
  // Preserve the native display-capture refresh with a standard constraint;
  // this is not a sender FPS floor or an application-generated frame clock.
  return input.applyConstraints({ ...constraints, frameRate: {
    ...(typeof rate === "object" ? rate : { ideal: rate }), min: 1,
  } });
}

export function stopSenderVideoTrack(track: MediaStreamTrack | null): void {
  if (!track) return;
  const input = inputs.get(track);
  input?.abort.abort();
  input?.track.stop();
  track.stop();
}
