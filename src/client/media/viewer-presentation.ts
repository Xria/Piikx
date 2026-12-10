import type { ServerMessage } from "../../shared/protocol";
import type { CopyKey } from "../ui/copy";
import type { SignalConnectionState } from "../types";
import type { VideoReceiveFailure } from "../webrtc/video-codec";

export type ViewerHostState =
  | "unknown"
  | "online"
  | "paused"
  | "offline"
  | "stopped";

export type ViewerRouteKind = "none" | "p2p" | "sfu";
/** Room role of a P2P upstream, known only from the current presence snapshot. */
export type ViewerRouteVia = "host" | "viewer";
/** Relay named by the route's `sfu-config`. */
export type ViewerRelayCarrier = "server" | "agora";

export type ViewerFailureCode =
  | "ROOM_NOT_FOUND"
  | "ROOM_ACCESS_DENIED"
  | "INVALID_TOKEN"
  | "ROOM_CLOSED"
  | "ROOM_FULL"
  | "STALE_CLIENT"
  | "SERVER_ERROR"
  | "SESSION_REPLACED"
  | "SIGNAL_TERMINATED"
  | "HOST_STOPPED"
  | "HOST_OFFLINE"
  | "ROUTE_EXHAUSTED"
  | "AUTOPLAY_BLOCKED"
  | VideoReceiveFailure
  | "PLAYBACK_FAILED";

export type ViewerMessageKey = Extract<CopyKey, `viewer.msg.${string}`>;
export type ViewerNoticeKey = Extract<CopyKey, `viewer.notice.${string}`>;

export type ViewerStage =
  | "joining"
  | "room-not-found"
  | "access-denied"
  | "invalid-invite"
  | "room-closed"
  | "room-full"
  | "stale-client"
  | "server-error"
  | "session-replaced"
  | "signal-terminated"
  | "host-paused"
  | "needs-play"
  | "playing"
  | "recovering"
  | "route-failed"
  | "video-rejected"
  | "playback-failed"
  | "waiting-host"
  | "host-offline"
  | "waiting-sfu"
  | "preparing-p2p"
  | "preparing-sfu"
  | "receiving"
  | "allocating";

interface ViewerRouteFact {
  revision: number;
  phase: "prepare" | "active";
  kind: ViewerRouteKind;
}

interface ViewerRouteStatusFact {
  revision: number;
  state: "waiting" | "failed";
}

// The latest upstream this Viewer was assigned. It outlives the following
// unassigned update so reassignment and exhaustion can name what was tried.
interface ViewerRouteAttemptFact {
  revision: number;
  kind: "p2p" | "sfu";
  via: ViewerRouteVia | null;
  carrier: ViewerRelayCarrier | null;
  /** The candidate transport connected at least once. */
  connected: boolean;
}

interface ViewerMediaFact {
  generation: number;
  boundAtRevision: number;
  proofEpoch: number;
  framePresented: boolean;
}

export interface ViewerPresentationState {
  access: "checking" | "ready" | "denied";
  accessFailure: ViewerFailureCode | null;
  signal: SignalConnectionState;
  host: ViewerHostState;
  revision: number | null;
  route: ViewerRouteFact | null;
  routeStatus: ViewerRouteStatusFact | null;
  attempt: ViewerRouteAttemptFact | null;
  connection:
    | "idle"
    | "connecting"
    | "connected"
    | "reconnecting"
    | "failed";
  media: ViewerMediaFact | null;
  retainedFrame: boolean;
  autoplayBlockedGeneration: number | null;
  playbackFailedGeneration: number | null;
  runtimeFailure: "SERVER_ERROR" | null;
  receiveFailure: VideoReceiveFailure | null;
}

export type ViewerPresentationAction =
  | {
      type: "access";
      access: ViewerPresentationState["access"];
      failure?: ViewerFailureCode | null;
    }
  | { type: "signal"; signal: SignalConnectionState }
  | { type: "receive-failure"; revision: number; failure: VideoReceiveFailure | null }
  | { type: "host"; host: ViewerHostState }
  | {
      type: "route";
      revision: number;
      phase: "prepare" | "active";
      kind: ViewerRouteKind;
      via?: ViewerRouteVia | null;
      authoritative?: boolean;
    }
  | {
      type: "route-status";
      revision: number;
      state: "waiting" | "failed";
    }
  | { type: "route-carrier"; revision: number; carrier: ViewerRelayCarrier }
  | { type: "candidate-connected"; revision: number }
  | {
      type: "connection";
      revision: number;
      connection: ViewerPresentationState["connection"];
    }
  | { type: "media-bound"; generation: number; revision: number }
  | {
      type: "frame-presented";
      generation: number;
      proofEpoch: number;
      revision: number;
    }
  | { type: "frame-proof-reset"; generation: number; revision: number }
  | { type: "frame-proof-rearm"; generation: number }
  | { type: "autoplay-blocked"; generation: number; revision: number }
  | { type: "autoplay-cleared"; generation: number }
  | { type: "playback-failed"; generation: number; revision: number }
  | { type: "media-cleared" }
  | { type: "sharing-stopped" }
  | { type: "server-error" };

export interface ViewerPresentation {
  stage: ViewerStage;
  messageKey: ViewerMessageKey;
  noticeKey: ViewerNoticeKey | null;
  overlay: "none" | "status" | "blocking";
  hasCurrentFrame: boolean;
  hasRetainedFrame: boolean;
  failureCode: ViewerFailureCode | null;
}

export const INITIAL_VIEWER_PRESENTATION_STATE: ViewerPresentationState = {
  access: "checking",
  accessFailure: null,
  signal: "offline",
  host: "unknown",
  revision: null,
  route: null,
  routeStatus: null,
  attempt: null,
  connection: "idle",
  media: null,
  retainedFrame: false,
  autoplayBlockedGeneration: null,
  playbackFailedGeneration: null,
  runtimeFailure: null,
  receiveFailure: null,
};

export function reduceViewerPresentation(
  state: ViewerPresentationState,
  action: ViewerPresentationAction,
): ViewerPresentationState {
  switch (action.type) {
    case "access":
      return {
        ...state,
        access: action.access,
        accessFailure:
          action.failure !== undefined
            ? action.failure
            : action.access === "ready"
              ? null
              : state.accessFailure,
        runtimeFailure:
          action.access === "ready" ? null : state.runtimeFailure,
      };
    case "signal":
      return { ...state, signal: action.signal };
    case "receive-failure":
      if (state.revision !== null && action.revision < state.revision) return state;
      if (state.receiveFailure === action.failure) return state;
      return { ...state, receiveFailure: action.failure };
    case "host": {
      if (action.host === "offline" && state.host === "stopped") {
        return state;
      }
      return {
        ...state,
        host: action.host,
        attempt: action.host === "online" ? state.attempt : null,
      };
    }
    case "route": {
      if (
        !action.authoritative &&
        state.revision !== null &&
        action.revision < state.revision
      ) {
        return state;
      }
      const revisionChanged = state.revision !== action.revision;
      const committedRoute = action.phase === "active" && action.kind !== "none";
      const reactivatingTerminalRoute =
        committedRoute && state.routeStatus?.state === "failed";
      return {
        ...state,
        revision: action.revision,
        attempt: nextRouteAttempt(state.attempt, action),
        receiveFailure: action.authoritative ? null : state.receiveFailure,
        route: {
          revision: action.revision,
          phase: action.phase,
          kind: action.kind,
        },
        routeStatus: action.authoritative
          ? null
          : !committedRoute &&
              (state.routeStatus?.revision === action.revision ||
                (action.kind === "none" && state.routeStatus?.state === "failed"))
            ? state.routeStatus
            : null,
        connection: action.authoritative && state.media === null
          ? action.kind === "none"
            ? "idle"
            : "connecting"
          : reactivatingTerminalRoute
            ? state.media
              ? "reconnecting"
              : "connecting"
            : revisionChanged && state.media === null
              ? action.kind === "none"
                ? "idle"
                : "connecting"
              : state.connection,
      };
    }
    case "route-status": {
      if (state.revision !== null && action.revision < state.revision) {
        return state;
      }
      const revisionChanged = state.revision !== action.revision;
      const terminal = action.state === "failed";
      const currentFrame = hasCurrentFrame(state);
      const currentMedia =
        terminal && state.media
          ? {
              ...state.media,
              proofEpoch: state.media.proofEpoch + 1,
              framePresented: false,
            }
          : state.media;
      return {
        ...state,
        revision: action.revision,
        routeStatus: {
          revision: action.revision,
          state: action.state,
        },
        connection: terminal
          ? "failed"
          : state.media
            ? state.connection
            : "connecting",
        media: currentMedia,
        autoplayBlockedGeneration: revisionChanged || terminal
          ? null
          : state.autoplayBlockedGeneration,
        retainedFrame:
          state.retainedFrame || (terminal && currentFrame),
      };
    }
    case "route-carrier":
      if (
        state.attempt?.revision !== action.revision ||
        state.attempt.kind !== "sfu" ||
        state.attempt.carrier === action.carrier
      ) {
        return state;
      }
      return { ...state, attempt: { ...state.attempt, carrier: action.carrier } };
    case "candidate-connected":
      if (state.attempt?.revision !== action.revision || state.attempt.connected) {
        return state;
      }
      return { ...state, attempt: { ...state.attempt, connected: true } };
    case "connection":
      if (state.revision !== null && action.revision < state.revision) {
        return state;
      }
      return {
        ...state,
        revision: Math.max(state.revision ?? 0, action.revision),
        connection: action.connection,
      };
    case "media-bound": {
      if (state.media && action.generation <= state.media.generation) {
        return state;
      }
      return {
        ...state,
        media: {
          generation: action.generation,
          boundAtRevision: action.revision,
          proofEpoch: 0,
          framePresented: false,
        },
        retainedFrame: false,
        autoplayBlockedGeneration: null,
        playbackFailedGeneration: null,
      };
    }
    case "frame-presented":
      if (
        !state.media ||
        state.media.generation !== action.generation ||
        state.media.proofEpoch !== action.proofEpoch
      ) {
        return state;
      }
      return {
        ...state,
        connection: "connected",
        media: { ...state.media, framePresented: true },
        retainedFrame: false,
        routeStatus: null,
        attempt: null,
        playbackFailedGeneration: null,
        receiveFailure: null,
      };
    case "frame-proof-reset":
      if (!state.media || state.media.generation !== action.generation) {
        return state;
      }
      return {
        ...state,
        media: {
          ...state.media,
          proofEpoch: state.media.proofEpoch + 1,
          framePresented: false,
        },
        retainedFrame: state.retainedFrame || state.media.framePresented,
      };
    case "frame-proof-rearm":
      if (!state.media || state.media.generation !== action.generation) {
        return state;
      }
      return {
        ...state,
        media: {
          ...state.media,
          proofEpoch: state.media.proofEpoch + 1,
        },
      };
    case "autoplay-blocked":
      if (
        !state.media ||
        state.media.generation !== action.generation ||
        state.playbackFailedGeneration === action.generation
      ) {
        return state;
      }
      return {
        ...state,
        autoplayBlockedGeneration: action.generation,
      };
    case "autoplay-cleared":
      if (state.autoplayBlockedGeneration !== action.generation) {
        return state;
      }
      return {
        ...state,
        autoplayBlockedGeneration: null,
      };
    case "playback-failed":
      if (
        !state.media ||
        state.media.generation !== action.generation
      ) {
        return state;
      }
      return {
        ...state,
        media: {
          ...state.media,
          proofEpoch: state.media.proofEpoch + 1,
          framePresented: false,
        },
        retainedFrame: state.retainedFrame || state.media.framePresented,
        autoplayBlockedGeneration: null,
        playbackFailedGeneration: action.generation,
      };
    case "media-cleared":
      return {
        ...state,
        media: null,
        retainedFrame: false,
        autoplayBlockedGeneration: null,
        playbackFailedGeneration: null,
      };
    case "sharing-stopped":
      return {
        ...state,
        host: "stopped",
        revision: null,
        route: null,
        routeStatus: null,
        attempt: null,
        connection: "idle",
        media: null,
        retainedFrame: false,
        autoplayBlockedGeneration: null,
        playbackFailedGeneration: null,
        runtimeFailure: null,
        receiveFailure: null,
      };
    case "server-error":
      return { ...state, runtimeFailure: "SERVER_ERROR" };
  }
}

export function deriveViewerPresentation(
  state: ViewerPresentationState,
): ViewerPresentation {
  const currentFrame = hasCurrentFrame(state);
  const retainedFrame = state.retainedFrame;
  const frameOverlay = retainedFrame ? "status" : "blocking";

  if (state.access === "checking") {
    return presentation("joining", "viewer.msg.joining", "blocking", state);
  }
  if (state.access === "denied") {
    switch (state.accessFailure) {
      case "ROOM_NOT_FOUND":
        return presentation(
          "room-not-found",
          "viewer.msg.notFound",
          "blocking",
          state,
        );
      case "ROOM_ACCESS_DENIED":
        return presentation(
          "access-denied",
          "viewer.msg.denied",
          "blocking",
          state,
        );
      case "INVALID_TOKEN":
        return presentation(
          "invalid-invite",
          "viewer.msg.invalidInvite",
          "blocking",
          state,
        );
      case "ROOM_CLOSED":
        return presentation("room-closed", "viewer.msg.closed", "blocking", state);
      case "ROOM_FULL":
        return presentation("room-full", "viewer.msg.full", "blocking", state);
      case "STALE_CLIENT":
        return presentation(
          "stale-client",
          "viewer.msg.stale",
          "blocking",
          state,
        );
      case "SESSION_REPLACED":
        return presentation(
          "session-replaced",
          "viewer.msg.sessionReplaced",
          "blocking",
          state,
        );
      case "SIGNAL_TERMINATED":
        return presentation(
          "signal-terminated",
          "viewer.msg.signalTerminated",
          "blocking",
          state,
        );
      default:
        return presentation(
          "server-error",
          "viewer.msg.joinUnavailable",
          "blocking",
          state,
        );
    }
  }

  if (state.host === "paused") {
    return presentation(
      "host-paused",
      "viewer.msg.hostPaused",
      currentFrame || retainedFrame ? "status" : "blocking",
      state,
    );
  }

  if (
    state.media &&
    state.autoplayBlockedGeneration === state.media.generation &&
    state.connection === "connected"
  ) {
    return presentation(
      "needs-play",
      "viewer.msg.needsPlay",
      "status",
      state,
      "AUTOPLAY_BLOCKED",
    );
  }

  if (currentFrame) {
    const signalRecovering =
      state.signal === "reconnecting" ||
      state.signal === "connecting";
    const mediaRecovering =
      state.connection === "reconnecting" || state.connection === "failed";
    return {
      ...presentation(
        mediaRecovering ? "recovering" : "playing",
        mediaRecovering ? "viewer.msg.recovering" : "viewer.msg.playing",
        "none",
        state,
      ),
      noticeKey: state.host === "offline"
        ? "viewer.notice.hostOffline"
        : signalRecovering
          ? "viewer.notice.signalRecovering"
          : null,
      failureCode: state.host === "offline" ? "HOST_OFFLINE" : null,
    };
  }

  // A failed route explains missing media only while the Host can publish.
  // Keep the fact: Host reconnection alone does not repair that route.
  if (state.host === "online" && state.routeStatus?.state === "failed") {
    if (state.receiveFailure) {
      return presentation("video-rejected", state.receiveFailure === "AV1_REJECTED"
        ? "viewer.msg.av1Rejected" : "viewer.msg.videoRejected", frameOverlay, state, state.receiveFailure);
    }
    return presentation(
      "route-failed",
      state.attempt?.connected
        ? "viewer.msg.routeFailedNoFrame"
        : state.attempt
          ? "viewer.msg.routeFailedConnect"
          : "viewer.msg.routeFailed",
      frameOverlay,
      state,
      "ROUTE_EXHAUSTED",
    );
  }

  if (
    state.media &&
    state.playbackFailedGeneration === state.media.generation
  ) {
    return presentation(
      "playback-failed",
      "viewer.msg.playbackFailed",
      frameOverlay,
      state,
      "PLAYBACK_FAILED",
    );
  }

  if (state.runtimeFailure === "SERVER_ERROR") {
    return presentation(
      "server-error",
      "viewer.msg.serverError",
      frameOverlay,
      state,
      "SERVER_ERROR",
    );
  }

  if (state.host === "stopped" || state.host === "unknown") {
    return presentation(
      "waiting-host",
      "viewer.msg.waitingHost",
      frameOverlay,
      state,
      state.host === "stopped" ? "HOST_STOPPED" : null,
    );
  }
  if (state.host === "offline") {
    return presentation(
      "host-offline",
      "viewer.msg.hostOffline",
      frameOverlay,
      state,
      "HOST_OFFLINE",
    );
  }

  if (state.routeStatus?.state === "waiting") {
    return presentation(
      "waiting-sfu",
      "viewer.msg.waitingSfu",
      frameOverlay,
      state,
    );
  }
  if (
    state.signal === "reconnecting" ||
    state.connection === "reconnecting" ||
    state.connection === "failed"
  ) {
    return presentation(
      "recovering",
      "viewer.msg.recovering",
      frameOverlay,
      state,
    );
  }
  if (state.media) {
    return presentation(
      "receiving",
      "viewer.msg.receiving",
      frameOverlay,
      state,
    );
  }
  const route = state.route;
  const preparingKind = route?.phase === "prepare"
    ? route.kind === "sfu" ? "sfu" : "p2p"
    : route?.kind === "p2p" || route?.kind === "sfu" ? route.kind : null;
  if (route && preparingKind) {
    return presentation(
      preparingKind === "sfu" ? "preparing-sfu" : "preparing-p2p",
      preparingMessage(
        preparingKind,
        state.attempt?.revision === route.revision ? state.attempt : null,
      ),
      frameOverlay,
      state,
    );
  }
  return presentation(
    "allocating",
    state.attempt ? "viewer.msg.reallocating" : "viewer.msg.allocating",
    frameOverlay,
    state,
  );
}

// Name only what the page knows about the current candidate: who sends it,
// which relay carries it, and whether its transport already connected.
function preparingMessage(
  kind: "p2p" | "sfu",
  attempt: ViewerRouteAttemptFact | null,
): ViewerMessageKey {
  if (attempt?.connected) return "viewer.msg.receiving";
  if (kind === "sfu") {
    return attempt?.carrier === "agora" ? "viewer.msg.preparingAgora" : "viewer.msg.preparingSfu";
  }
  return attempt?.via === "host" ? "viewer.msg.preparingP2pHost"
    : attempt?.via === "viewer" ? "viewer.msg.preparingRelay"
    : "viewer.msg.preparingP2p";
}

function nextRouteAttempt(
  attempt: ViewerRouteAttemptFact | null,
  action: Extract<ViewerPresentationAction, { type: "route" }>,
): ViewerRouteAttemptFact | null {
  const { kind } = action;
  if (kind === "none") return action.authoritative ? null : attempt;
  if (attempt?.revision === action.revision && attempt.kind === kind) {
    const via = action.via ?? attempt.via;
    return via === attempt.via ? attempt : { ...attempt, via };
  }
  return {
    revision: action.revision,
    kind,
    via: kind === "p2p" ? action.via ?? null : null,
    carrier: null,
    connected: false,
  };
}

export function viewerFailureFromServerCode(
  code: Extract<ServerMessage, { type: "error" }>["code"],
): ViewerFailureCode | null {
  switch (code) {
    case "ROOM_NOT_FOUND":
      return "ROOM_NOT_FOUND";
    case "ROOM_ACCESS_DENIED":
      return "ROOM_ACCESS_DENIED";
    case "INVALID_TOKEN":
    case "AUTH_REQUIRED":
      return "INVALID_TOKEN";
    case "ROOM_FULL":
      return "ROOM_FULL";
    case "SERVER_ERROR":
      return "SERVER_ERROR";
    default:
      return null;
  }
}

function hasCurrentFrame(state: ViewerPresentationState): boolean {
  return state.media?.framePresented === true;
}

function presentation(
  stage: ViewerStage,
  messageKey: ViewerMessageKey,
  overlay: ViewerPresentation["overlay"],
  state: ViewerPresentationState,
  failureCode: ViewerFailureCode | null =
    state.access === "denied" ? state.accessFailure : null,
): ViewerPresentation {
  const currentFrame = hasCurrentFrame(state);
  return {
    stage,
    messageKey,
    noticeKey: null,
    overlay,
    hasCurrentFrame: currentFrame,
    hasRetainedFrame: state.retainedFrame,
    failureCode,
  };
}
