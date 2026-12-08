import { MIN_VIDEO_BITRATE } from "./video-capture-limits";

export interface OutboundEdgeCounts {
  readonly activeEdges: number;
  readonly shareAudioEdges: number;
}

export interface HostUploadBudgetInput extends OutboundEdgeCounts {
  totalUploadBitrate: number | null;
  profileMaxBitrate: number;
  hasShareAudio: boolean;
  screenAudioBitrate: number;
  voiceSendTracks: number;
  roomVoiceBitrate: number;
}

export interface HostUploadBudget {
  perEdgeCap: number;
  clampedToFloor: boolean;
  audioReserve: number;
  limited: boolean;
}

function floorToKbps(bitrate: number): number {
  return Math.floor(bitrate / 1_000) * 1_000;
}

export function computeHostUploadBudget(input: HostUploadBudgetInput): HostUploadBudget {
  const { totalUploadBitrate, profileMaxBitrate, activeEdges, shareAudioEdges,
    hasShareAudio, screenAudioBitrate, voiceSendTracks, roomVoiceBitrate } = input;
  const audioReserve = shareAudioEdges * screenAudioBitrate + voiceSendTracks * roomVoiceBitrate;
  if (totalUploadBitrate === null) {
    return { perEdgeCap: profileMaxBitrate, clampedToFloor: false, audioReserve, limited: false };
  }

  const previewAudio = activeEdges === 0 && hasShareAudio ? screenAudioBitrate : 0;
  const videoPool = Math.max(0, totalUploadBitrate - audioReserve - previewAudio);
  const rawPerEdge = floorToKbps(videoPool / Math.max(1, activeEdges));
  const perEdgeCap = Math.min(profileMaxBitrate, Math.max(MIN_VIDEO_BITRATE, rawPerEdge));
  return {
    perEdgeCap,
    clampedToFloor: activeEdges > 0 && rawPerEdge < MIN_VIDEO_BITRATE,
    audioReserve,
    limited: perEdgeCap < profileMaxBitrate,
  };
}

/** Original screen-share layer targets satisfy origHigh >= origLow >= MIN_VIDEO_BITRATE. */
export function splitDualLayerBudget(origHigh: number, origLow: number, perEdgeCap: number): { high: number; low: number } {
  if (origHigh + origLow <= perEdgeCap) return { high: origHigh, low: origLow };

  const lowTarget = Math.max(150_000, floorToKbps(perEdgeCap / 5));
  // The half-cap bound takes precedence over the 150 kbps target so high can match low at tight caps.
  const low = Math.max(1_000, Math.min(origLow, lowTarget, floorToKbps(perEdgeCap / 2)));
  const high = Math.min(origHigh, floorToKbps(perEdgeCap - low));
  return { high, low };
}

export type OutboundEdge = { hasShareAudio: boolean } & (
  | { kind: "p2p"; local?: boolean; state: "preparing" | "new" | "connecting" | "connected" | "disconnected" | "failed" | "closed" }
  | { kind: "sfu"; activeCount: number; state: "preparing" | "active" | "failed" | "closed" }
  | { kind: "agora"; state: "connecting" | "publishing" | "withdrawn" | "failed" | "closed" }
  | { kind: "loopback" }
);

function countsAsActive(edge: OutboundEdge): boolean {
  switch (edge.kind) {
    case "p2p":
      return !edge.local && (edge.state === "preparing" || edge.state === "new" ||
        edge.state === "connecting" || edge.state === "connected");
    case "sfu":
      return edge.activeCount > 0 && edge.state !== "failed" && edge.state !== "closed";
    case "agora":
      return edge.state === "connecting" || edge.state === "publishing";
    case "loopback":
      return false;
  }
}

export class OutboundEdgeRegistry {
  private readonly active = new Map<string, boolean>();
  private shareAudioEdges = 0;

  get counts(): OutboundEdgeCounts {
    return { activeEdges: this.active.size, shareAudioEdges: this.shareAudioEdges };
  }

  /** Register before creating the transport and reuse its connection ID on promotion. Returns whether counts changed. */
  update(edgeId: string, edge: OutboundEdge): boolean {
    if (!countsAsActive(edge)) return this.remove(edgeId);

    const previousAudio = this.active.get(edgeId);
    if (previousAudio === edge.hasShareAudio) return false;
    this.active.set(edgeId, edge.hasShareAudio);
    this.shareAudioEdges += Number(edge.hasShareAudio) - Number(previousAudio ?? false);
    return true;
  }

  /** Remove a discarded or retired edge. Returns whether counts changed. */
  remove(edgeId: string): boolean {
    const previousAudio = this.active.get(edgeId);
    if (!this.active.delete(edgeId)) return false;
    if (previousAudio) this.shareAudioEdges--;
    return true;
  }
}
