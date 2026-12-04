#define NOMINMAX
#include "capture_geometry.h"

#include <cassert>
#include <iostream>

int main() {
  using namespace piik::capture;
  const SIZE captured{1280, 960};
  const SIZE monitor{1920, 1080};
  const auto presentation = [&](DISPLAYCONFIG_SCALING scaling,
                                DISPLAYCONFIG_ROTATION rotation =
                                    DISPLAYCONFIG_ROTATION_IDENTITY) {
    return DisplayedFrameSize(captured, captured, monitor, scaling, rotation);
  };
  const auto expect_rect = [&](SIZE content, RECT expected) {
    const RECT actual = FitFrameRect(content, monitor);
    assert(EqualRect(&actual, &expected));
  };

  expect_rect(presentation(DISPLAYCONFIG_SCALING_STRETCHED), {0, 0, 1920, 1080});
  for (const auto scaling : {DISPLAYCONFIG_SCALING_IDENTITY,
                            DISPLAYCONFIG_SCALING_CENTERED,
                            DISPLAYCONFIG_SCALING_ASPECTRATIOCENTEREDMAX,
                            DISPLAYCONFIG_SCALING_CUSTOM,
                            DISPLAYCONFIG_SCALING_PREFERRED}) {
    expect_rect(presentation(scaling), {240, 0, 1680, 1080});
  }
  // A window/texture that is not the desktop raster must not inherit its stretch.
  expect_rect(DisplayedFrameSize(captured, monitor, monitor,
                                 DISPLAYCONFIG_SCALING_STRETCHED,
                                 DISPLAYCONFIG_ROTATION_IDENTITY),
              {240, 0, 1680, 1080});
  expect_rect(DisplayedFrameSize(monitor, captured, monitor,
                                 DISPLAYCONFIG_SCALING_STRETCHED,
                                 DISPLAYCONFIG_ROTATION_IDENTITY),
              {0, 0, 1920, 1080});
  for (const auto rotation : {DISPLAYCONFIG_ROTATION_ROTATE90,
                              DISPLAYCONFIG_ROTATION_ROTATE270}) {
    const SIZE rotated = presentation(DISPLAYCONFIG_SCALING_STRETCHED, rotation);
    assert(rotated.cx == 1080 && rotated.cy == 1920);
  }
  expect_rect(presentation(DISPLAYCONFIG_SCALING_STRETCHED,
                            DISPLAYCONFIG_ROTATION_ROTATE180),
              {0, 0, 1920, 1080});
  expect_rect(DisplayedFrameSize(captured, captured, {},
                                 DISPLAYCONFIG_SCALING_STRETCHED,
                                 DISPLAYCONFIG_ROTATION_IDENTITY),
              {240, 0, 1680, 1080});
  const RECT wide = FitFrameRect({2560, 1080}, monitor);
  assert(wide.left == 0 && wide.right == 1920 && wide.top > 0 && wide.bottom < 1080);
  const auto expect_size = [&](SIZE content, SIZE expected) {
    const SIZE actual = BoundedFrameSize(content, monitor);
    assert(actual.cx == expected.cx && actual.cy == expected.cy);
  };
  expect_size({1080, 1920}, {606, 1080});
  expect_size({3440, 1440}, {1920, 802});
  expect_size({640, 480}, {640, 480});
  expect_size({641, 481}, {640, 480});
  expect_size({3840, 2160}, monitor);
  expect_size(presentation(DISPLAYCONFIG_SCALING_STRETCHED), monitor);
  try {
    (void)BoundedFrameSize({}, monitor);
    assert(false);
  } catch (const std::invalid_argument&) {}

  constexpr SIZE encode_minimum{kMinHardwareH264Width, kMinHardwareH264Height};
  const auto expect_encode_size = [&](SIZE adapted, SIZE source, SIZE expected,
                                      SIZE ceiling = {1280, 720}) {
    const SIZE actual = ClampEncodeFrameSize(adapted, source, encode_minimum, ceiling);
    assert(actual.cx == expected.cx && actual.cy == expected.cy);
  };
  expect_encode_size({640, 360}, {1280, 720}, {640, 360});
  expect_encode_size({641, 361}, {1280, 720}, {640, 360});
  expect_encode_size({88, 300}, {264, 900}, {176, 600});
  expect_encode_size({320, 72}, {960, 216}, {640, 144});
  expect_encode_size({88, 400}, {264, 1200}, {176, 720});
  expect_encode_size({160, 28}, {160, 28}, {176, 144});
  expect_encode_size({120, 1000}, {120, 1000}, {176, 1000}, monitor);
  expect_encode_size({60, 500}, {120, 1000}, {176, 1000}, monitor);
  expect_encode_size({500, 40}, {500, 40}, {500, 144});
  expect_encode_size({32, 32}, {64, 64}, {64, 64}, {64, 64});
  try {
    (void)ClampEncodeFrameSize({0, 28}, {160, 28}, encode_minimum, monitor);
    assert(false);
  } catch (const std::invalid_argument&) {}
  std::cout << "Windows capture presentation geometry passed.\n";
}
