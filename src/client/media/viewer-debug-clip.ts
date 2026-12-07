import type { IceConfig, ServerMessage } from "../../shared/protocol";
import { debugEvent } from "../lib/debug";
import type { SignalingClient } from "../lib/signaling";
import {
  DEBUG_CLIP_CHANNEL,
  DEBUG_CLIP_TRANSFER_MS,
  MAX_DEBUG_CLIP_BYTES,
  clipBitsPerSecond,
  clipRecorderSupported,
  pickClipEncoderConfig,
  recordPresentedVideo,
  sendClip,
  waitForClipChannel,
} from "./video-clip";
import { hasScreenshotFrame } from "./video-screenshot";

type ClipRequest = Extract<ServerMessage, { type: "debug-clip-request" }>;
type ClipSignal = Extract<ServerMessage, { type: "debug-clip-signal" }>;
type ClipRoute = Pick<Extract<ServerMessage, { type: "debug-screenshot-ready" }>, "codec" | "route"> & {
  bitrateKbps?: number | null;
};

interface ClipSession {
  requestId: string;
  abort: AbortController;
  connection: RTCPeerConnection | null;
}

/**
 * Answers Host clip rounds: records the presented picture while a direct
 * connection to the Host forms, then sends the file over its data channel.
 * Nothing is uploaded to the server.
 */
export function createViewerDebugClip({ getVideo, getIceConfig, readRoute, sendSignal, sendFailure }: {
  getVideo: () => HTMLVideoElement | null;
  getIceConfig: () => IceConfig | null;
  readRoute: () => ClipRoute;
  sendSignal: (requestId: string, signal: Parameters<SignalingClient["sendDebugClipSignal"]>[1]) => void;
  sendFailure: SignalingClient["sendDebugScreenshotFailed"];
}) {
  let current: ClipSession | null = null;

  function cancel() {
    const session = current;
    current = null;
    session?.abort.abort();
    session?.connection?.close();
  }

  async function start({ requestId, seconds }: ClipRequest) {
    cancel();
    const fail = (reason: Parameters<typeof sendFailure>[1]) => {
      sendFailure(requestId, reason);
      debugEvent("debug-screenshot", "clip-failed", { requestId, reason });
    };
    const video = getVideo();
    if (!hasScreenshotFrame(video)) {
      fail("no-frame");
      return;
    }
    if (!clipRecorderSupported()) {
      fail("unsupported");
      return;
    }

    const session: ClipSession = current = { requestId, abort: new AbortController(), connection: null };
    const { signal } = session.abort;
    const deadline = window.setTimeout(() => session.abort.abort(), seconds * 1_000 + DEBUG_CLIP_TRANSFER_MS);
    let stage: "config" | "record" | "connect" | "send" = "config";
    try {
      const { codec, route, bitrateKbps } = readRoute();
      const bitsPerSecond = clipBitsPerSecond(bitrateKbps);
      const config = await pickClipEncoderConfig(video.videoWidth, video.videoHeight, bitsPerSecond);
      if (current !== session) return;
      signal.throwIfAborted();
      if (!config) {
        fail("unsupported");
        return;
      }

      stage = "connect";
      const iceConfig = getIceConfig();
      if (!iceConfig) throw new Error("No ICE configuration");
      const connection = session.connection = new RTCPeerConnection({ iceServers: iceConfig.iceServers });
      const channel = connection.createDataChannel(DEBUG_CLIP_CHANNEL, { ordered: true });
      connection.addEventListener("icecandidate", ({ candidate }) => {
        if (candidate && current === session) sendSignal(requestId, { candidate: candidate.toJSON() });
      });

      // Connect while recording so the file can leave as soon as it is done.
      const offer = await connection.createOffer();
      await connection.setLocalDescription(offer);
      if (current !== session) return;
      sendSignal(requestId, { description: connection.localDescription ?? offer });
      stage = "record";
      debugEvent("debug-screenshot", "clip-recording", { requestId, seconds, encoderCodec: config.codec, bitsPerSecond });
      const clip = await recordPresentedVideo(video, { seconds, config, signal });
      if (clip.blob.size === 0 || clip.blob.size > MAX_DEBUG_CLIP_BYTES) throw new Error("Unusable clip size");
      stage = "connect";
      await waitForClipChannel(channel, connection, signal);
      stage = "send";
      await sendClip(channel, {
        mimeType: clip.mimeType, bytes: clip.blob.size, width: clip.width, height: clip.height,
        durationMs: Math.round(clip.durationMs), frames: clip.frames, bitsPerSecond,
        ...(codec && /^video\/[A-Za-z0-9.+-]{1,32}$/.test(codec) ? { codec } : {}),
        ...(route ? { route } : {}),
      }, clip.blob, signal);
      debugEvent("debug-screenshot", "clip-sent", {
        requestId, bytes: clip.blob.size, durationMs: Math.round(clip.durationMs), frames: clip.frames,
      });
    } catch (error) {
      if (current !== session) return;
      debugEvent("debug-screenshot", "clip-error", { requestId, stage, error: String(error) });
      const reason = { config: "unsupported", record: "capture-failed", connect: "p2p-failed", send: "upload-failed" } as const;
      fail(reason[stage]);
    } finally {
      window.clearTimeout(deadline);
      if (current === session) current = null;
      session.connection?.close();
    }
  }

  async function handleSignal({ requestId, description, candidate }: ClipSignal) {
    const session = current;
    if (!session?.connection || session.requestId !== requestId) return;
    try {
      if (description) await session.connection.setRemoteDescription(description);
      else if (candidate) await session.connection.addIceCandidate(candidate);
    } catch {
      // A rejected answer or candidate leaves the connection unopened; the
      // transfer stage reports that as p2p-failed.
    }
  }

  return { cancel, start, handleSignal };
}
