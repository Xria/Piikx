import { readFileSync } from "node:fs";
import { createContext, runInContext } from "node:vm";
import ts from "typescript";
import { describe, expect, it, vi } from "vitest";
import { computeHostUploadBudget, OutboundEdgeRegistry, type OutboundEdge } from "../src/client/media/host-upload-budget";
import { QUALITY_PROFILES, screenAudioBitrate, type QualitySettings } from "../src/client/media/quality";
import { NativeSenderPeer } from "../src/client/native/native-sender-peer";
import { DEFAULT_ROOM_VOICE_BITRATE } from "../src/client/room-voice/browser-endpoint";
import { HostPeer } from "../src/client/webrtc/host-peer";

// Exercise the page's actual budget owner without mounting the page.
const source = ts.createSourceFile("HostPage.tsx", readFileSync(
  new URL("../src/client/pages/HostPage.tsx", import.meta.url), "utf8",
), ts.ScriptTarget.Latest, true, ts.ScriptKind.TSX);
const owners = new Set(["shareCarriesAudio", "hostUploadCounts", "uploadCap", "uploadCappedProfile", "endpointProfile",
  "provisionalProfile", "uploadBudgetLimited", "syncUploadBudget", "changeUploadLimit"]);
const functions: string[] = [];
(function collect(node: ts.Node): void {
  if (ts.isFunctionDeclaration(node) && node.name && owners.delete(node.name.text)) functions.push(node.getText(source));
  ts.forEachChild(node, collect);
})(source);
if (owners.size) throw new Error(`Missing Host owner: ${[...owners].join(", ")}`);
const executable = ts.transpileModule(functions.join("\n"), { compilerOptions: { target: ts.ScriptTarget.ES2022 } }).outputText;

const profile: QualitySettings = { ...QUALITY_PROFILES["1080p60"], maxBitrate: 20_000_000 };
const audio = screenAudioBitrate(profile.maxAudioBitrate);
function ref<T>(current: T) { return { current }; }
function browserPeer(connectionId: string, connectionState: RTCPeerConnectionState = "connected") {
  return Object.assign(Object.create(HostPeer.prototype) as HostPeer, {
    connectionId, getSnapshot: () => ({ connectionState }), updateProfile: vi.fn(async () => true),
  });
}

function fixture(limit: number | null, peers: object[], mode: "browser" | "native" | "ingress" = "browser") {
  const client = { setUploadLimit: vi.fn(async () => undefined) };
  const ingress = { shareId: "ingress-share", connectionId: "ingress-edge", setUploadLimit: vi.fn(async () => true) };
  const route = { setUploadLimit: vi.fn() };
  const state = {
    computeHostUploadBudget, OutboundEdgeRegistry, screenAudioBitrate, HostPeer, debugEvent: vi.fn(), debugError: vi.fn(),
    saveRoomPreferences: vi.fn(), setUploadStatus: vi.fn(), setUploadLimitValue: vi.fn(),
    streamRef: ref({ getAudioTracks: () => [{}] }), qualitySettingsRef: ref(profile),
    uploadLimitRef: ref(limit), uploadReservationsRef: ref(new Set<string>()), publicationUploadRef: ref(new Map<string, OutboundEdge>()),
    voiceUploadRef: ref({ tracks: 0, bitrate: DEFAULT_ROOM_VOICE_BITRATE }), appliedUploadCapRef: ref<number | null | undefined>(undefined),
    uploadBudgetKeyRef: ref(""),
    peersRef: ref(new Map(peers.map((peer, index) => [`viewer-${index}`, peer]))), hostProvisionalChildRef: ref(null),
    hostSfuRouteRef: ref(route), nativeConnection: { current: client },
    nativeModeRef: ref(mode === "native"), nativeShareGenerationRef: ref<string | null>(mode === "browser" ? null : "native-share"),
    nativeMediaIngressRef: ref(mode === "ingress" ? ingress : null),
  };
  const context = createContext({ ...state });
  runInContext(executable, context);
  return { ...state, client, ingress, route, sync: () => context.syncUploadBudget() as Promise<void>,
    change: (value: number | null) => context.changeUploadLimit(value) as void };
}

describe("Host upload budget coordination", () => {
  it("splits the total across Browser edges once and leaves Native senders to the App", async () => {
    const first = browserPeer("first"), second = browserPeer("second");
    const native = Object.assign(Object.create(NativeSenderPeer.prototype) as NativeSenderPeer, {
      connectionId: "native", getSnapshot: () => ({ connectionState: "connected" }), updateProfile: vi.fn(async () => true),
    });
    const current = fixture(24_000_000, [first, second, native]);
    await current.sync();
    const cap = Math.floor((24_000_000 - 3 * audio) / 3 / 1_000) * 1_000;
    expect(current.setUploadStatus).toHaveBeenCalledWith(expect.objectContaining({ activeEdges: 3 }));
    for (const peer of [first, second]) expect(peer.updateProfile).toHaveBeenCalledExactlyOnceWith({ ...profile, maxBitrate: cap });
    expect(native.updateProfile).not.toHaveBeenCalled();
    expect(current.route.setUploadLimit).toHaveBeenCalledExactlyOnceWith(cap);
    expect(current.client.setUploadLimit).not.toHaveBeenCalled();

    await current.sync();
    expect(first.updateProfile).toHaveBeenCalledOnce();
    expect(current.route.setUploadLimit).toHaveBeenCalledOnce();
  });

  it("budgets reservations and publications before they send and drops retired edges", async () => {
    const peer = browserPeer("peer");
    const current = fixture(24_000_000, [peer, browserPeer("failed", "failed")], "native");
    current.uploadReservationsRef.current.add("next");
    current.publicationUploadRef.current.set("publication:sfu", { kind: "sfu", state: "active", activeCount: 0, hasShareAudio: true });
    current.publicationUploadRef.current.set("publication:agora", { kind: "agora", state: "publishing", hasShareAudio: true });
    await current.sync();
    const cap = Math.floor((24_000_000 - 3 * audio) / 3 / 1_000) * 1_000;
    expect(peer.updateProfile).toHaveBeenCalledWith({ ...profile, maxBitrate: cap });
    expect(current.client.setUploadLimit).toHaveBeenCalledExactlyOnceWith("native-share", cap, undefined);

    current.uploadReservationsRef.current.clear();
    current.publicationUploadRef.current.set("publication:agora", { kind: "agora", state: "withdrawn", hasShareAudio: true });
    await current.sync();
    expect(peer.updateProfile).toHaveBeenLastCalledWith(profile);
    expect(current.client.setUploadLimit).toHaveBeenLastCalledWith("native-share", 20_000_000, undefined);
  });

  it("caps the App ingress input and its receiver source, then restores both when cleared", async () => {
    const current = fixture(12_000_000, [], "ingress");
    current.uploadReservationsRef.current.add("first");
    current.uploadReservationsRef.current.add("second");
    await current.sync();
    const cap = Math.floor((12_000_000 - 2 * audio) / 2 / 1_000) * 1_000;
    expect(current.ingress.setUploadLimit).toHaveBeenCalledExactlyOnceWith(cap);
    expect(current.client.setUploadLimit).toHaveBeenCalledExactlyOnceWith("ingress-share", cap, "ingress-edge");

    current.change(null);
    await vi.waitFor(() => expect(current.client.setUploadLimit).toHaveBeenLastCalledWith("ingress-share", null, "ingress-edge"));
    expect(current.saveRoomPreferences).toHaveBeenCalledWith({ hostMaxTotalUploadBitrate: null });
    expect(current.ingress.setUploadLimit).toHaveBeenLastCalledWith(null);
    expect(current.route.setUploadLimit).toHaveBeenLastCalledWith(null);
  });
});
