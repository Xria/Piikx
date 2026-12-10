import { z } from "zod";
import { routeRelaySchema, viewerRoutePreferenceSchema } from "../../shared/protocol";
import { MIN_VIDEO_BITRATE, VIDEO_CAPTURE_LIMITS } from "../media/video-capture-limits";
import { remoteControlModeSchema, remoteShortcutKeySchema } from "../remote-control/protocol";
import { MAX_PLAYBACK_BUFFER_TARGET_MS } from "../webrtc/receiver-buffer-target";

const STORAGE_KEY = "piik:room-preferences:v1";
export const DEBUG_SCREENSHOT_DELAY_OPTIONS = [1, 2, 3, 4, 5] as const;
export const DEFAULT_DEBUG_SCREENSHOT_DELAY_SECONDS = 2;
export const debugScreenshotDelaySecondsSchema = z.literal(DEBUG_SCREENSHOT_DELAY_OPTIONS)
  .catch(DEFAULT_DEBUG_SCREENSHOT_DELAY_SECONDS).default(DEFAULT_DEBUG_SCREENSHOT_DELAY_SECONDS);
export const DEBUG_CLIP_SECONDS_OPTIONS = [5, 15] as const;
export const DEFAULT_DEBUG_CLIP_SECONDS = 5;
export const debugClipSecondsSchema = z.literal(DEBUG_CLIP_SECONDS_OPTIONS)
  .catch(DEFAULT_DEBUG_CLIP_SECONDS).default(DEFAULT_DEBUG_CLIP_SECONDS);
export const CHAT_OVERLAY_LIMITS = { scale: [.8, 1.3], opacity: [.4, 1], speed: [.5, 1.5] } as const;
export const CHAT_OVERLAY_DEFAULTS = { scale: 1, opacity: 1, speed: 1, colorBySender: false };
export const REMOTE_KEYBOARD_PAGES = ["letters", "symbols", "functions", "text"] as const;
const unitCoordinate = z.number().min(0).max(1);
const stickPosition = z.object({ x: unitCoordinate, y: unitCoordinate });

const roomPreferencesSchema = z.object({
  pictureFit: z.enum(["contain", "cover", "fill"]).default("contain"),
  pictureRotation: z.union([z.literal(0), z.literal(90), z.literal(180), z.literal(270)]).catch(0).default(0),
  previewAutoPause: z.boolean().default(true),
  debugScreenshotDelaySeconds: debugScreenshotDelaySecondsSchema,
  debugClipSeconds: debugClipSecondsSchema,
  screenBufferTargetMs: z.number().min(0).max(MAX_PLAYBACK_BUFFER_TARGET_MS).nullable().default(null),
  routePreference: viewerRoutePreferenceSchema.default("auto"),
  // Server relay is the last choice: an SFU edge prefers Agora's free minutes
  // unless the Host explicitly saved another relay.
  hostRelay: routeRelaySchema.default("agora-economy"),
  hostMaxTotalUploadBitrate: z.number().int().min(MIN_VIDEO_BITRATE).max(VIDEO_CAPTURE_LIMITS.maxVideoBitrate)
    .nullable().catch(null).default(null),
  overlayEnabled: z.boolean().default(false),
  overlayAppearance: z.object({
    scale: z.number().min(CHAT_OVERLAY_LIMITS.scale[0]).max(CHAT_OVERLAY_LIMITS.scale[1]),
    opacity: z.number().min(CHAT_OVERLAY_LIMITS.opacity[0]).max(CHAT_OVERLAY_LIMITS.opacity[1]),
    speed: z.number().min(CHAT_OVERLAY_LIMITS.speed[0]).max(CHAT_OVERLAY_LIMITS.speed[1]).default(CHAT_OVERLAY_DEFAULTS.speed),
    colorBySender: z.boolean().default(CHAT_OVERLAY_DEFAULTS.colorBySender),
  }).default(CHAT_OVERLAY_DEFAULTS),
  voiceInput: z.object({ deviceId: z.string(), volume: z.number().min(0).max(2), voiceProcessing: z.boolean() })
    .default({ deviceId: "", volume: 1, voiceProcessing: true }),
  voiceListeningVolume: z.number().min(0).max(2).default(1),
  keyboardPage: z.enum(REMOTE_KEYBOARD_PAGES).default("letters"),
  combineKeys: z.boolean().default(false),
  remoteReleaseKey: remoteShortcutKeySchema.default(10),
  remoteStopKey: remoteShortcutKeySchema.default(10),
  virtualSticksEnabled: z.boolean().default(true),
  stickPositions: z.object({ left: stickPosition.optional(), right: stickPosition.optional() }).default({}),
  touchOnlySticks: z.boolean().default(false),
  remoteTouchMode: z.enum(["direct", "trackpad"]).default("direct"),
  remoteControlMode: remoteControlModeSchema.exclude(["off"]).default("ask"),
});
export type RoomPreferences = z.infer<typeof roomPreferencesSchema>;

// Personal choices belong to this Browser origin, never to a room grant or
// held input. Other preference owners (quality, language, theme) stay separate.
export function readRoomPreferences(): RoomPreferences {
  try {
    const stored = window.localStorage.getItem(STORAGE_KEY);
    const result = roomPreferencesSchema.safeParse(stored ? JSON.parse(stored) : {});
    if (result.success) return result.data;
  } catch {
    // Room tools remain usable when optional Browser storage is unavailable.
  }
  return roomPreferencesSchema.parse({});
}

export function saveRoomPreferences(patch: Partial<RoomPreferences>): void {
  const result = roomPreferencesSchema.safeParse({ ...readRoomPreferences(), ...patch });
  if (!result.success) return;
  try {
    window.localStorage.setItem(STORAGE_KEY, JSON.stringify(result.data));
  } catch {
    // A preference write must not turn an applied action into a failure.
  }
}
