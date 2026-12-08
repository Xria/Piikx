import type { QualityResolution } from "../../shared/protocol";

export const MIN_VIDEO_BITRATE = 100_000;

export interface VideoCaptureLimits {
  maxVideoResolution: QualityResolution;
  maxVideoPixels: number;
  maxVideoMacroblocksPerSecond: number;
  maxVideoFramerate: number;
  maxVideoBitrate: number;
}

// Current output boundary, independent of descriptive wire bounds and UI presets.
// H.264 Level 5.2 bounds frame area, processing rate and bitrate independently.
// Keep a finite 240 fps scheduling budget; ultrawide/high-refresh inputs need
// not fit a named preset. Actual output still depends on the source and encoder.
export const VIDEO_CAPTURE_LIMITS: VideoCaptureLimits = {
  maxVideoResolution: { width: 8192, height: 8192 },
  maxVideoPixels: 36_864 * 16 * 16,
  maxVideoMacroblocksPerSecond: 2_073_600,
  maxVideoFramerate: 240,
  maxVideoBitrate: 240_000_000,
};
