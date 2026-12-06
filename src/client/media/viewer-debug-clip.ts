import type { IceConfig, ServerMessage } from "../../shared/protocol";
import { debugEvent } from "../lib/debug";
import type { SignalingClient } from "../lib/signaling";
import {
  DEBUG_CLIP_CHANNEL,
  DEBUG_CLIP_TRANSFER_MS,
  MAX_DEBUG_CLIP_BYTES,
  clipBitsPerSecond,
  clipRecorderMimeType,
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
  connection: RTCPeerConnection;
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
    session?.connection.close();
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
    const mimeType = clipRecorderMimeType();
    if (!mimeType) {
      fail("unsupported");
      return;
    }
    const iceConfig = getIceConfig();
    let connection: RTCPeerConnection;
    try {
      if (!iceConfig) throw new Error("No ICE configuration");
      connection = new RTCPeerConnection({ iceServers: iceConfig.iceServers });
    } catch {
      fail("p2p-failed");
      return;
    }

    const session: ClipSession = current = { requestId, abort: new AbortController(), connection };
    const { signal } = session.abort;
    const deadline = window.setTimeout(() => session.abort.abort(), seconds * 1_000 + DEBUG_CLIP_TRANSFER_MS);
    const channel = connection.createDataChannel(DEBUG_CLIP_CHANNEL, { ordered: true });
    connection.addEventListener("icecandidate", ({ candidate }) => {
      if (candidate && current === session) sendSignal(requestId, { candidate: candidate.toJSON() });
    });
    const { codec, route, bitrateKbps } = readRoute();
    const bitsPerSecond = clipBitsPerSecond(bitrateKbps);
    let stage: "record" | "connect" | "send" = "connect";
    try {
      // Connect while recording so the file can leave as soon as it is done.
      const offer = await connection.createOffer();
      await connection.setLocalDescription(offer);
      if (current !== session) return;
      sendSignal(requestId, { description: connection.localDescription ?? offer });
      stage = "record";
      debugEvent("debug-screenshot", "clip-recording", { requestId, seconds, mimeType, bitsPerSecond });
      const clip = await recordPresentedVideo(video, { seconds, mimeType, videoBitsPerSecond: bitsPerSecond, signal });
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
      fail(stage === "record" ? "capture-failed" : stage === "connect" ? "p2p-failed" : "upload-failed");
    } finally {
      window.clearTimeout(deadline);
      if (current === session) current = null;
      connection.close();
    }
  }

  async function handleSignal({ requestId, description, candidate }: ClipSignal) {
    const session = current;
    if (!session || session.requestId !== requestId) return;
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
