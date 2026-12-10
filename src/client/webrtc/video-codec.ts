import { parse } from "sdp-transform";

/** The compatible codec that every Browser, App, relay and SFU path can carry. */
export type BrowserVideoCodec = "h264" | "vp8";
export type BrowserVideoCodecMode = "vp8" | "auto" | "h264" | "av1";
export type BrowserVideoCodecLabel = BrowserVideoCodec | "av1";

export interface BrowserVideoCodecPreference {
  primary: BrowserVideoCodec;
  vp8Fallback: boolean;
  /** Host Browser direct edges offer AV1 Main before the compatible codec. */
  av1: boolean;
}

export const VP8_ONLY_VIDEO_CODEC: BrowserVideoCodecPreference = {
  primary: "vp8",
  vp8Fallback: false,
  av1: false,
};

export function automaticVideoCodecPreference(
  codec: BrowserVideoCodec,
  av1 = false,
): BrowserVideoCodecPreference {
  return { primary: codec, vp8Fallback: codec === "h264", av1 };
}

export function manualVideoCodecPreference(
  codec: BrowserVideoCodec,
): BrowserVideoCodecPreference {
  return { primary: codec, vp8Fallback: false, av1: false };
}

export function videoCodecLabel(
  preference: BrowserVideoCodecPreference,
): BrowserVideoCodecLabel {
  return preference.av1 ? "av1" : preference.primary;
}

/** Describes the App's actual native codec. Native AV1 has no compatible
 * Browser codec; its primary is never offered by a Browser sender. */
export function nativeVideoCodecPreference(
  codec: BrowserVideoCodecLabel,
): BrowserVideoCodecPreference {
  return codec === "av1"
    ? { primary: "h264", vp8Fallback: false, av1: true }
    : manualVideoCodecPreference(codec);
}

const REPAIR_CODEC_MIME_TYPES = new Set([
  "video/rtx",
  "video/red",
  "video/ulpfec",
  "video/flexfec-03",
]);

function videoCapabilities(): RTCRtpCodec[] {
  return RTCRtpSender.getCapabilities?.("video")?.codecs ?? [];
}

function vp8Codecs(codecs: readonly RTCRtpCodec[]): RTCRtpCodec[] {
  return codecs.filter(
    ({ mimeType }) => mimeType.toLowerCase() === "video/vp8",
  );
}

// High (CABAC, 8x8 transform) before Main before the Baseline family. A
// receiver without High still negotiates a later Browser-listed profile.
function h264ProfileRank({ sdpFmtpLine }: RTCRtpCodec): number {
  const profile = /(?:^|;)\s*profile-level-id=([0-9a-f]{2})/i.exec(sdpFmtpLine ?? "")?.[1]?.toLowerCase();
  return profile === "64" ? 0 : profile === "4d" ? 1 : 2;
}

function h264ModeOneCodecs(codecs: readonly RTCRtpCodec[]): RTCRtpCodec[] {
  return codecs.filter(({ mimeType, sdpFmtpLine }) => {
    if (mimeType.toLowerCase() !== "video/h264") {
      return false;
    }
    return (
      !sdpFmtpLine ||
      /(?:^|;)\s*packetization-mode=1(?:;|$)/i.test(sdpFmtpLine)
    );
  }).sort((left, right) => h264ProfileRank(left) - h264ProfileRank(right));
}

// AV1 Main (profile 0, 8/10-bit 4:2:0); an absent profile parameter means 0.
// Other profiles need a receiver that also decodes 4:4:4 or 12-bit video.
function av1MainCodecs(codecs: readonly RTCRtpCodec[]): RTCRtpCodec[] {
  return codecs.filter(({ mimeType, sdpFmtpLine }) =>
    mimeType.toLowerCase() === "video/av1" &&
    (/(?:^|;)\s*profile=([0-9]+)/i.exec(sdpFmtpLine ?? "")?.[1] ?? "0") === "0",
  );
}

export function supportsAv1Send(): boolean {
  return typeof RTCRtpSender !== "undefined" && av1MainCodecs(videoCapabilities()).length > 0;
}

export function supportsAv1Receive(): boolean {
  return typeof RTCRtpReceiver !== "undefined" &&
    av1MainCodecs(RTCRtpReceiver.getCapabilities?.("video")?.codecs ?? []).length > 0;
}

/** Whether this Browser can decode a local App preview or relay of this codec. */
export function supportsNativeCodecReceive(codec: BrowserVideoCodecLabel): boolean {
  return codec === "vp8" || (codec === "h264" ? supportsH264Receive() : supportsAv1Receive());
}

export function supportsH264Receive(): boolean {
  return typeof RTCRtpReceiver !== "undefined" &&
    h264ModeOneCodecs(RTCRtpReceiver.getCapabilities?.("video")?.codecs ?? []).length > 0;
}

function repairCodecs(codecs: readonly RTCRtpCodec[]): RTCRtpCodec[] {
  return codecs.filter(({ mimeType }) =>
    REPAIR_CODEC_MIME_TYPES.has(mimeType.toLowerCase()),
  );
}

function applyCodecs(
  transceiver: RTCRtpTransceiver,
  codecs: RTCRtpCodec[],
): boolean {
  if (typeof transceiver.setCodecPreferences !== "function") {
    return false;
  }
  try {
    transceiver.setCodecPreferences(codecs);
    return true;
  } catch {
    return false;
  }
}

export function applyVideoCodecPreference(
  transceiver: RTCRtpTransceiver,
  preference: BrowserVideoCodecPreference,
): boolean {
  if (typeof RTCRtpSender === "undefined") {
    return false;
  }
  const codecs = videoCapabilities();
  const vp8 = vp8Codecs(codecs);
  if (
    (preference.primary === "vp8" || preference.vp8Fallback) &&
    vp8.length === 0
  ) {
    return false;
  }
  const h264 =
    preference.primary === "h264" ? h264ModeOneCodecs(codecs) : [];
  if (preference.primary === "h264" && h264.length === 0) {
    return false;
  }
  // A receiver without AV1 selects the compatible codec from the same offer.
  return applyCodecs(transceiver, [
    ...(preference.av1 ? av1MainCodecs(codecs) : []),
    ...h264,
    ...(preference.primary === "vp8" || preference.vp8Fallback ? vp8 : []),
    ...repairCodecs(codecs),
  ]);
}

export function applyProbeCodec(
  transceiver: RTCRtpTransceiver,
  codec: "h264" | "av1",
): boolean {
  if (typeof RTCRtpSender === "undefined") {
    return false;
  }
  const codecs = videoCapabilities();
  const probed = codec === "av1" ? av1MainCodecs(codecs) : h264ModeOneCodecs(codecs);
  return probed.length > 0 &&
    applyCodecs(transceiver, [...probed, ...repairCodecs(codecs)]);
}

/** Remove only attributes of codecs excluded from a locally generated offer.
 * Firefox can retain them after setCodecPreferences (Mozilla bug 1909443),
 * making the whole offer unparseable in Chromium. Do not rewrite codec choices,
 * valid feedback, unknown attributes or answers with asymmetric payload types.
 */
export function normalizeVideoOfferSdp(sdp: string): string {
  let payloads: Set<number> | null = null;
  let changed = false;
  const lines = sdp.split(/\r?\n/).filter(line => {
    if (line.startsWith("m=")) {
      const fields = line.trim().split(/\s+/);
      payloads = fields[0] === "m=video" && fields.length >= 4
        ? new Set(fields.slice(3).map(Number)) : null;
    }
    const attribute = /^a=(?:fmtp|rtcp-fb):(\d+)(?:\s|$)/.exec(line);
    if (payloads && attribute && !payloads.has(Number(attribute[1]))) {
      changed = true;
      return false;
    }
    return true;
  });
  return changed ? lines.join(sdp.includes("\r\n") ? "\r\n" : "\n") : sdp;
}

/** AV1_REJECTED names an AV1-only offer, which the Host can replace with H264. */
export type VideoReceiveFailure = "VIDEO_REJECTED" | "AV1_REJECTED";

export class VideoReceiveRejectedError extends Error {
  constructor(readonly failure: VideoReceiveFailure) { super("Browser rejected the offered video"); }
}

// JSEP rejects a media section with port zero. Let the Browser negotiate codecs;
// reject only an answer that explicitly declines every offered sending video.
export function requireReceivingVideo(
  offer: RTCSessionDescriptionInit,
  answer: RTCSessionDescriptionInit,
): void {
  if (offer.type !== "offer" || answer.type !== "answer" || !offer.sdp || !answer.sdp) return;
  const remote = parse(offer.sdp), local = parse(answer.sdp);
  const sendingVideo = remote.media.flatMap((media, index) => {
    const direction = media.direction ?? remote.direction;
    return media.type === "video" && (media.port !== 0 || media.bundleOnly !== undefined) &&
      direction !== "inactive" && direction !== "recvonly" ? [index] : [];
  });
  if (sendingVideo.length === 0 || !sendingVideo.every(index =>
    local.media[index]?.type === "video" && local.media[index]?.port === 0,
  )) return;
  const offered = sendingVideo.flatMap(index => (remote.media[index]?.rtp ?? [])
    .map(({ codec }) => `video/${codec.toLowerCase()}`)
    .filter(mimeType => !REPAIR_CODEC_MIME_TYPES.has(mimeType)));
  throw new VideoReceiveRejectedError(offered.length > 0 && offered.every(mimeType => mimeType === "video/av1")
    ? "AV1_REJECTED" : "VIDEO_REJECTED");
}
