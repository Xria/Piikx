import { afterEach, expect, it, vi } from "vitest";
import { readRoomPreferences, saveRoomPreferences } from "../src/client/lib/room-preferences";
import { RoomInteractionSession } from "../src/client/lib/room-interactions";

afterEach(() => vi.unstubAllGlobals());

function storage() {
  const values = new Map<string, string>();
  vi.stubGlobal("window", { localStorage: {
    getItem: (key: string) => values.get(key) ?? null,
    setItem: (key: string, value: string) => values.set(key, value),
  } });
  return values;
}

it("defaults an unsaved relay to Agora economy and keeps an explicit server choice", () => {
  const values = storage();
  expect(readRoomPreferences().hostRelay).toBe("agora-economy");
  saveRoomPreferences({ hostRelay: "server" });
  expect(readRoomPreferences().hostRelay).toBe("server");
  // Any other preference write persists the current default too.
  values.clear();
  saveRoomPreferences({ pictureFit: "cover" });
  expect(JSON.parse(values.get("piik:room-preferences:v1")!).hostRelay).toBe("agora-economy");
  expect(readRoomPreferences().hostRelay).toBe("agora-economy");
});

it("keeps independent room-tool choices across reads without storing private runtime fields", () => {
  const values = storage();
  expect(readRoomPreferences().previewAutoPause).toBe(true);
  expect(readRoomPreferences().remoteTouchMode).toBe("direct");
  expect(readRoomPreferences().virtualSticksEnabled).toBe(true);
  expect(readRoomPreferences().touchOnlySticks).toBe(false);
  saveRoomPreferences({ pictureFit: "cover", pictureRotation: 270, previewAutoPause: false, routePreference: "p2p", keyboardPage: "text", combineKeys: true });
  saveRoomPreferences({ remoteControlMode: "password", remoteReleaseKey: 9, remoteStopKey: 8, remoteTouchMode: "trackpad", virtualSticksEnabled: false, touchOnlySticks: true,
    voiceListeningVolume: 1.5, voiceInput: { deviceId: "", volume: 2, voiceProcessing: true } });
  expect(readRoomPreferences()).toMatchObject({ pictureFit: "cover", pictureRotation: 270, previewAutoPause: false, routePreference: "p2p", keyboardPage: "text",
    combineKeys: true, remoteControlMode: "password", remoteReleaseKey: 9, remoteStopKey: 8, remoteTouchMode: "trackpad", virtualSticksEnabled: false, touchOnlySticks: true,
    voiceListeningVolume: 1.5, voiceInput: { deviceId: "", volume: 2, voiceProcessing: true } });

  // Storage accepts only the preference contract, even if a caller supplies a
  // room snapshot with credentials, text or actual held input by mistake.
  saveRoomPreferences(Object.assign({ overlayEnabled: true }, {
    password: "private", grant: "private", text: "private", modifiers: ["ControlLeft"], controller: "other-peer",
  }));
  const saved = JSON.parse([...values.values()][0]);
  expect(saved.overlayEnabled).toBe(true);
  expect(saved.remoteControlMode).toBe("password");
  for (const field of ["password", "grant", "text", "modifiers", "controller"]) expect(saved).not.toHaveProperty(field);
  expect([...values.values()][0]).not.toContain("private");
  expect(readRoomPreferences().pictureFit).toBe("cover");
  saveRoomPreferences(JSON.parse('{"remoteTouchMode":"unknown"}'));
  expect(readRoomPreferences().remoteTouchMode).toBe("trackpad");
  values.set("piik:room-preferences:v1", JSON.stringify({ pictureFit: "cover", pictureRotation: 45 }));
  expect(readRoomPreferences()).toMatchObject({ pictureFit: "cover", pictureRotation: 0, remoteTouchMode: "direct", virtualSticksEnabled: true });
  values.set("piik:room-preferences:v1", JSON.stringify({ overlayAppearance: { scale: 1.2, opacity: .7 } }));
  expect(readRoomPreferences().overlayAppearance).toEqual({ scale: 1.2, opacity: .7, speed: 1, colorBySender: false });
});

it("rejects malformed saved data and invalid patches while retaining useful defaults", () => {
  const values = storage();
  const defaults = readRoomPreferences();
  saveRoomPreferences({ remoteControlMode: "room" });
  const [key] = [...values.keys()];
  saveRoomPreferences(JSON.parse('{"remoteControlMode":"off"}'));
  expect(readRoomPreferences().remoteControlMode).toBe("room");
  for (const raw of ["{", "null", JSON.stringify({ overlayAppearance: { scale: 100, opacity: 0 } }), JSON.stringify({ remoteTouchMode: "unknown" })]) {
    values.set(key, raw);
    expect(readRoomPreferences()).toEqual(defaults);
  }
});

it("persists a bounded receive buffer target independently from room voice", () => {
  storage();
  expect(readRoomPreferences().screenBufferTargetMs).toBeNull();
  saveRoomPreferences({ voiceListeningVolume: 1.5 });
  for (const target of [300, 0, 4000, null]) {
    saveRoomPreferences({ screenBufferTargetMs: target });
    expect(readRoomPreferences().screenBufferTargetMs).toBe(target);
    expect(readRoomPreferences().voiceListeningVolume).toBe(1.5);
  }
  saveRoomPreferences({ screenBufferTargetMs: 4001 });
  expect(readRoomPreferences().screenBufferTargetMs).toBeNull();
});

it("persists and clears the host upload limit in the browser's room preferences", () => {
  const values = storage();
  expect(readRoomPreferences().hostMaxTotalUploadBitrate).toBeNull();
  for (const bitrate of [100_000, 24_000_000, 240_000_000, null]) {
    saveRoomPreferences({ hostMaxTotalUploadBitrate: bitrate });
    expect(readRoomPreferences().hostMaxTotalUploadBitrate).toBe(bitrate);
  }
  expect(JSON.parse(values.get("piik:room-preferences:v1")!)).toHaveProperty("hostMaxTotalUploadBitrate", null);
});

it.each([99_999, 240_000_001, 100_000.5, "24000000"])("falls back to unlimited for an invalid upload limit of %j", (bitrate) => {
  const values = storage();
  values.set("piik:room-preferences:v1", JSON.stringify({ hostMaxTotalUploadBitrate: bitrate, pictureFit: "cover" }));
  expect(readRoomPreferences()).toMatchObject({ hostMaxTotalUploadBitrate: null, pictureFit: "cover" });
});

it("restores overlay choices in a new room without restoring messages or room authority", () => {
  storage();
  const first = new RoomInteractionSession(() => true);
  first.setOverlayEnabled(true);
  first.setOverlayAppearance({ scale: 100, opacity: -1, speed: .8, colorBySender: true });
  first.close();
  const next = new RoomInteractionSession(() => true);
  expect(next.getSnapshot()).toMatchObject({ overlayEnabled: true, overlayAppearance: { scale: 1.3, opacity: .4, speed: .8, colorBySender: true },
    ready: false, peerId: null, messages: [], overlayMessages: [], reactions: [], pending: null });
  next.close();
});

it("keeps room tools working when Browser storage is unavailable", () => {
  vi.stubGlobal("window", { get localStorage() { throw new Error("storage denied"); } });
  expect(readRoomPreferences()).toMatchObject({ pictureFit: "contain", routePreference: "auto", remoteControlMode: "ask", remoteTouchMode: "direct" });
  expect(() => saveRoomPreferences({ keyboardPage: "symbols" })).not.toThrow();
  const session = new RoomInteractionSession(() => true);
  session.setOverlayEnabled(true);
  session.setOverlayAppearance({ scale: 1.2, opacity: .5 });
  expect(session.getSnapshot()).toMatchObject({ overlayEnabled: true, overlayAppearance: { scale: 1.2, opacity: .5 } });
  session.close();
});
