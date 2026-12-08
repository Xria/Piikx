#pragma once

#include "video_bounds.h"

#include <windows.h>

#include <algorithm>
#include <cmath>
#include <stdexcept>

namespace piik::capture {

inline constexpr LONG kMinHardwareH264Width = 176;
inline constexpr LONG kMinHardwareH264Height = 144;
// Covers Chromium's measured AV1 MFT minimums: NVIDIA 130x66, AMD/Intel
// 114x82 and Qualcomm 256x128.
inline constexpr LONG kMinHardwareAv1Width = 256;
inline constexpr LONG kMinHardwareAv1Height = 144;

inline SIZE DisplayedFrameSize(SIZE captured, SIZE desktop, SIZE target,
                               DISPLAYCONFIG_SCALING scaling,
                               DISPLAYCONFIG_ROTATION rotation) {
  if (scaling != DISPLAYCONFIG_SCALING_STRETCHED ||
      captured.cx != desktop.cx || captured.cy != desktop.cy ||
      target.cx <= 0 || target.cy <= 0 ||
      target.cx > 16'384 || target.cy > 16'384) {
    return captured;
  }
  switch (rotation) {
    case DISPLAYCONFIG_ROTATION_IDENTITY:
    case DISPLAYCONFIG_ROTATION_ROTATE180:
      return target;
    case DISPLAYCONFIG_ROTATION_ROTATE90:
    case DISPLAYCONFIG_ROTATION_ROTATE270:
      return {target.cy, target.cx};
    default:
      return captured;
  }
}

inline RECT FitFrameRect(SIZE content, SIZE output) {
  const double scale = std::min(static_cast<double>(output.cx) / content.cx,
                                static_cast<double>(output.cy) / content.cy);
  const LONG width = std::min(output.cx, std::max<LONG>(
      2, static_cast<LONG>(std::llround(content.cx * scale)) & ~1L));
  const LONG height = std::min(output.cy, std::max<LONG>(
      2, static_cast<LONG>(std::llround(content.cy * scale)) & ~1L));
  const LONG left = (output.cx - width) / 2;
  const LONG top = (output.cy - height) / 2;
  return {left, top, left + width, top + height};
}

// A quality profile is an output ceiling, not a canvas to pad or upscale into.
// Keep even dimensions for NV12; WebRTC can further adapt this bounded source.
inline SIZE BoundedFrameSize(SIZE content, SIZE ceiling) {
  if (content.cx <= 0 || content.cy <= 0 || ceiling.cx < 2 || ceiling.cy < 2)
    throw std::invalid_argument("Invalid capture presentation dimensions");
  const double scale = std::min({1.0,
      static_cast<double>(ceiling.cx) / content.cx,
      static_cast<double>(ceiling.cy) / content.cy});
  return {
      std::max<LONG>(2, static_cast<LONG>(content.cx * scale) & ~1L),
      std::max<LONG>(2, static_cast<LONG>(content.cy * scale) & ~1L),
  };
}

inline SIZE ClampEncodeFrameSize(SIZE adapted, SIZE source, SIZE minimum, SIZE ceiling) {
  if (adapted.cx <= 0 || adapted.cy <= 0 || source.cx <= 0 || source.cy <= 0 ||
      minimum.cx < 2 || minimum.cy < 2 || ceiling.cx < 2 || ceiling.cy < 2)
    throw std::invalid_argument("Invalid capture encode dimensions");

  const LONG min_width = std::max<LONG>(2, std::min(minimum.cx, ceiling.cx) & ~1L);
  const LONG min_height = std::max<LONG>(2, std::min(minimum.cy, ceiling.cy) & ~1L);
  const LONG max_width = ceiling.cx & ~1L;
  const LONG max_height = ceiling.cy & ~1L;
  if (adapted.cx >= min_width && adapted.cy >= min_height) {
    return {std::clamp(adapted.cx, min_width, max_width) & ~1L,
            std::clamp(adapted.cy, min_height, max_height) & ~1L};
  }

  // Recover resolution within the source and ceiling. The converter pads any
  // remaining shortfall on the axis that needs it.
  const double lift = std::max(static_cast<double>(min_width) / adapted.cx,
                               static_cast<double>(min_height) / adapted.cy);
  const double max_lift = std::max(1.0, std::min({
      static_cast<double>(source.cx) / adapted.cx,
      static_cast<double>(source.cy) / adapted.cy,
      static_cast<double>(max_width) / adapted.cx,
      static_cast<double>(max_height) / adapted.cy}));
  const double scale = std::min(lift, max_lift);
  const auto round_axis = [scale](LONG dimension, LONG lower, LONG upper) {
    const auto rounded = static_cast<LONG>(
        std::ceil(std::min(dimension * scale, static_cast<double>(upper))));
    return std::clamp((rounded + 1) & ~1L, lower, upper);
  };
  return {round_axis(adapted.cx, min_width, max_width),
          round_axis(adapted.cy, min_height, max_height)};
}

}  // namespace piik::capture
