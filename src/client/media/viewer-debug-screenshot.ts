import type { ServerMessage } from "../../shared/protocol";
import { debugEvent } from "../lib/debug";
import { sitePath } from "../lib/site-path";
import type { SignalingClient } from "../lib/signaling";
import { captureVideoFramePng, hasScreenshotFrame } from "./video-screenshot";

type ScreenshotRequest = Extract<ServerMessage, { type: "debug-screenshot-request" }>;
type ScreenshotRoute = Pick<Extract<ServerMessage, { type: "debug-screenshot-ready" }>, "codec" | "route">;

export function createViewerDebugScreenshotUpload({ getVideo, readRoute, sendFailure }: {
  getVideo: () => HTMLVideoElement | null;
  readRoute: () => ScreenshotRoute;
  sendFailure: SignalingClient["sendDebugScreenshotFailed"];
}) {
  let pending: AbortController | null = null;

  function cancel() {
    const controller = pending;
    pending = null;
    controller?.abort();
  }

  async function upload({ requestId, uploadToken }: ScreenshotRequest) {
    const fail = (reason: Parameters<typeof sendFailure>[1]) => {
      sendFailure(requestId, reason);
      debugEvent("debug-screenshot", "viewer-failed", { requestId, reason });
    };
    cancel();
    const video = getVideo();
    if (!hasScreenshotFrame(video)) {
      fail("no-frame");
      return;
    }

    const controller = pending = new AbortController();
    const { codec, route } = readRoute();
    let deadline: number | undefined;
    try {
      const screenshot = await captureVideoFramePng(video);
      if (controller.signal.aborted) return;
      if (!screenshot) {
        fail("capture-failed");
        return;
      }
      const { blob, width, height, colorSpace } = screenshot;
      if (width > 16_384 || height > 16_384) {
        fail("upload-failed");
        return;
      }
      const headers = new Headers({
        Authorization: `Bearer ${uploadToken}`,
        "Content-Type": "image/png",
        "X-Piik-Width": String(width),
        "X-Piik-Height": String(height),
      });
      if (codec && /^video\/[A-Za-z0-9.+-]{1,32}$/i.test(codec)) headers.set("X-Piik-Codec", codec);
      if (route) headers.set("X-Piik-Route", route);
      if (colorSpace) headers.set("X-Piik-Color-Space", JSON.stringify(colorSpace));

      deadline = window.setTimeout(() => controller.abort(), 15_000);
      const response = await fetch(sitePath("/api/debug-screenshot"), {
        method: "POST", headers, body: blob, redirect: "error", signal: controller.signal,
      });
      if (pending !== controller) return;
      if (!response.ok) {
        fail("upload-failed");
        return;
      }
      debugEvent("debug-screenshot", "viewer-uploaded", { requestId, width, height, codec, route, colorSpace });
    } catch {
      if (pending === controller) fail("upload-failed");
    } finally {
      window.clearTimeout(deadline);
      if (pending === controller) pending = null;
    }
  }

  return { cancel, upload };
}
