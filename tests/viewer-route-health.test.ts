import { readFileSync } from "node:fs";
import { createContext, runInContext } from "node:vm";
import ts from "typescript";
import { afterEach, expect, it, vi } from "vitest";
import { EMPTY_METRICS } from "../src/client/types";
import type { ViewerSfuRoute } from "../src/client/media/viewer-sfu-route";
import type { ViewerPeerEvents } from "../src/client/webrtc/viewer-peer";

// Exercise the page's actual media callbacks, without needing a physical game.
const source = ts.createSourceFile("ViewerPage.tsx", readFileSync(
  new URL("../src/client/pages/ViewerPage.tsx", import.meta.url), "utf8",
), ts.ScriptTarget.Latest, true, ts.ScriptKind.TSX);
const owners = new Set(["ensurePeer", "ensurePendingPeerRoute", "reportActivePeerFailure", "notePeerReceiveFailure",
  "noteReceiveFailure", "ensureViewerSfuRoute", "clearPeerState"]);
const functions: string[] = [];
function collect(node: ts.Node): void {
  if (ts.isFunctionDeclaration(node) && node.name && owners.delete(node.name.text)) {
    functions.push(node.getText(source));
  }
  ts.forEachChild(node, collect);
}
collect(source);
if (owners.size) throw new Error("Viewer route owner was not found");
const executable = ts.transpile(functions.join("\n"), { target: ts.ScriptTarget.ES2022 });

afterEach(() => vi.useRealTimers());

it.each([true, false])("retains quiet media and edge recovery while Host signaling is online=%s", (hostOnline) => {
  vi.useFakeTimers();
  let events!: ViewerPeerEvents;
  let recovering = false;
  const peer = {
    isRecovering: () => recovering,
    getConnectionIdentity: () => ({ parentPeerId: "host", connectionId: "edge" }),
    hasConnectionId: (id: string) => id === "edge",
    dispose: vi.fn(),
  };
  const send = vi.fn();
  const reportPeerFailure = vi.fn(() => true);
  const setPeerSnapshot = vi.fn();
  const stopRelay = vi.fn();
  const dispatchPresentation = vi.fn();
  const context = createContext({
    Date, active: true, currentHostOnline: hostOnline,
    currentShareGeneration: null,
    currentIceConfig: { iceServers: [] }, currentRoutePolicy: { natPrediction: false },
    currentRouteRevision: 1, currentRouteAssignment: { upstream: { kind: "peer", peerId: "host" } },
    activePeerMetrics: null, peerRef: { current: null },
    signal: { send }, viewerSfuRoute: { reportPeerFailure },
    createViewerMediaPeer: (_config: unknown, callbacks: ViewerPeerEvents) => { events = callbacks; return peer; },
    createOwnedViewerRestartSender: () => vi.fn(),
    offerPeerQualityEvidence: vi.fn(), setPeerSnapshot,
    clearUpstreamState: () => peer.dispose(), relayChildEvidenceStore: { clear: vi.fn() },
    viewerRelay: { stop: stopRelay }, invalidatePresentedMedia: vi.fn(),
    dispatchPresentation, connectionFact: (state: string) => state,
  });
  runInContext(executable + "\nensurePeer();", context);
  const snapshot = {
    peerId: "host", connectionId: "edge", connectionState: "connected" as const,
    metrics: { ...EMPTY_METRICS, intervalFramesDecoded: 0 },
  };
  // Silence also occurs for a live, minimized source; elapsed time cannot locate
  // the fault in a route, even if audio or incomplete video packets still arrive.
  for (let second = 0; second < 40; second += 2) {
    vi.advanceTimersByTime(2_000);
    events.onUpdate(snapshot as Parameters<ViewerPeerEvents["onUpdate"]>[0]);
  }
  events.onUpdate({ ...snapshot, metrics: { ...snapshot.metrics, intervalFramesDecoded: 30 } } as Parameters<ViewerPeerEvents["onUpdate"]>[0]);
  expect(send).not.toHaveBeenCalled();
  expect(reportPeerFailure).not.toHaveBeenCalled();
  expect(setPeerSnapshot).toHaveBeenLastCalledWith(expect.objectContaining({
    metrics: expect.objectContaining({ intervalFramesDecoded: 30 }),
  }));
  // Recovery has already begun before the media peer publishes its failed
  // snapshot. A signaling outage must not dispose it or healthy descendants.
  recovering = true;
  events.onUpdate({ ...snapshot, connectionState: "failed" } as Parameters<ViewerPeerEvents["onUpdate"]>[0]);
  expect(peer.dispose).not.toHaveBeenCalled();
  expect(stopRelay).not.toHaveBeenCalled();
  expect(dispatchPresentation).toHaveBeenLastCalledWith({ type: "connection", revision: 1, connection: "reconnecting" });
  recovering = false;
  events.onUpdate(snapshot as Parameters<ViewerPeerEvents["onUpdate"]>[0]);
  expect(dispatchPresentation).toHaveBeenLastCalledWith({ type: "connection", revision: 1, connection: "connected" });
  events.onRecoveryExhausted?.("host", "edge");
  expect(reportPeerFailure).toHaveBeenCalledExactlyOnceWith("host", "edge");
});

it("reports each receive failure once per share across the P2P and SFU callbacks", () => {
  let peerEvents!: ViewerPeerEvents;
  let sfuEvents!: ConstructorParameters<typeof ViewerSfuRoute>[1];
  const send = vi.fn(() => true);
  const dispatchPresentation = vi.fn();
  const context = createContext({
    active: true, currentPeerId: "viewer", currentShareGeneration: null, reportedReceiveFailures: null,
    currentIceConfig: { iceServers: [] }, currentRoutePolicy: { natPrediction: false },
    pendingPeer: { revision: 1, candidateConnectionId: "edge" }, provePendingPeer: vi.fn(),
    viewerSfuRoute: null, viewerSfuRouteRef: { current: null },
    screenBufferTargetRef: { current: null }, refreshScreenBufferStatus: vi.fn(),
    createViewerMediaPeer: (_config: unknown, callbacks: ViewerPeerEvents) => {
      peerEvents = callbacks;
      return { isConnected: () => false };
    },
    ViewerSfuRoute: class {
      constructor(_peerId: string, callbacks: typeof sfuEvents) { sfuEvents = callbacks; }
      setPlaybackBufferTarget() {}
    },
    createOwnedViewerRestartSender: () => vi.fn(), dispatchPresentation, signal: { send },
  });
  runInContext(executable + "\nensurePendingPeerRoute(); ensureViewerSfuRoute();", context);
  const rejectPeerAv1 = () => peerEvents.onUpdate({
    connectionId: "edge", connectionState: "failed", metrics: EMPTY_METRICS, error: { key: "viewer.msg.av1Rejected" },
  } as Parameters<ViewerPeerEvents["onUpdate"]>[0]);
  rejectPeerAv1();
  expect(send).not.toHaveBeenCalled();
  expect(dispatchPresentation).toHaveBeenCalledWith({ type: "receive-failure", revision: 1, failure: "AV1_REJECTED" });

  context.currentShareGeneration = "share_generation_first";
  rejectPeerAv1();
  sfuEvents.onSfuFailure!("AV1_REJECTED", 2);
  sfuEvents.onSfuFailure!("VIDEO_REJECTED", 2);
  rejectPeerAv1();
  sfuEvents.onSfuFailure!("VIDEO_REJECTED", 2);
  context.currentShareGeneration = "share_generation_second";
  sfuEvents.onSfuFailure!("AV1_REJECTED", 3);
  rejectPeerAv1();

  expect(dispatchPresentation).toHaveBeenCalledWith({ type: "receive-failure", revision: 2, failure: "VIDEO_REJECTED" });
  expect(send.mock.calls).toEqual([
    [{ type: "viewer-receive-failure", shareGeneration: "share_generation_first", failure: "AV1_REJECTED" }],
    [{ type: "viewer-receive-failure", shareGeneration: "share_generation_first", failure: "VIDEO_REJECTED" }],
    [{ type: "viewer-receive-failure", shareGeneration: "share_generation_second", failure: "AV1_REJECTED" }],
  ]);
});
