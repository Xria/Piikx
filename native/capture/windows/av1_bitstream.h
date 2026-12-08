#pragma once

#include "capture_error.h"
#include "capture_output.h"

#include <cstddef>
#include <cstdint>
#include <vector>

namespace piik::capture::windows {

// One encoder's low-overhead AV1 OBU stream (AV1 spec 5.3). The RTP payload
// format requires obu_has_size_field; Pion drops temporal delimiters itself.
class Av1Stream final {
 public:
  // Validates one temporal unit and returns whether it starts a coded video
  // sequence. A key frame without a sequence header receives the latest one,
  // so the RTP N bit and a late receiver's first decodable frame stay aligned.
  bool Normalize(std::vector<uint8_t>& bytes) {
    size_t offset = 0, insert_at = 0;
    bool sequence = false, frame = false, key = false;
    while (offset < bytes.size()) {
      const uint8_t header = bytes[offset];
      if (header & 0x80) Fail("bitstream-av1-obu", "AV1 OBU forbidden bit is set");
      if ((header & 0x02) == 0) Fail("bitstream-av1-obu-size", "AV1 OBU lacks obu_size");
      const uint8_t type = (header >> 3) & 0x0f;
      size_t cursor = offset + 1 + ((header & 0x04) ? 1 : 0);
      uint64_t size = 0;
      for (int index = 0;; ++index) {
        if (index == 8 || cursor >= bytes.size())
          Fail("bitstream-av1-obu-size", "AV1 OBU size is truncated");
        const uint8_t value = bytes[cursor++];
        size |= static_cast<uint64_t>(value & 0x7f) << (7 * index);
        if ((value & 0x80) == 0) break;
      }
      if (size > bytes.size() - cursor) Fail("bitstream-av1-obu-size", "AV1 OBU exceeds its temporal unit");
      const size_t end = cursor + static_cast<size_t>(size);
      switch (type) {
        case kSequenceHeader:
          // seq_profile f(3), still_picture f(1), reduced_still_picture_header f(1).
          if (size == 0 || (bytes[cursor] >> 5) != 0 || (bytes[cursor] & 0x08))
            Fail("bitstream-av1-profile", "AV1 sequence header is not a Main video sequence");
          sequence_header_.assign(bytes.begin() + offset, bytes.begin() + end);
          sequence = true;
          break;
        case kTemporalDelimiter:
          if (offset == 0) insert_at = end;
          break;
        case kFrameHeader:
        case kFrame:
          // Without a reduced still-picture header the uncompressed header
          // starts with show_existing_frame f(1), frame_type f(2), show_frame f(1).
          if (size == 0) Fail("bitstream-av1-frame", "AV1 frame header is empty");
          frame = true;
          key = key || (bytes[cursor] & 0xf0) == 0x10;
          break;
        case kTileGroup:
        case kMetadata:
        case kRedundantFrameHeader:
        case kPadding:
          break;
        default:
          Fail("bitstream-av1-obu-type", "AV1 temporal unit has an unexpected OBU type");
      }
      offset = end;
    }
    if (!frame) Fail("bitstream-av1-frame", "AV1 temporal unit has no frame");
    if (key && !sequence) {
      if (sequence_header_.empty())
        Fail("bitstream-av1-sequence-header", "AV1 key frame lacks a sequence header");
      if (bytes.size() + sequence_header_.size() > kMaxProductAccessUnitBytes)
        Fail("output-buffer-bounds", "AV1 key frame exceeds the access-unit bound");
      bytes.insert(bytes.begin() + static_cast<ptrdiff_t>(insert_at),
                   sequence_header_.begin(), sequence_header_.end());
    }
    if (!started_ && !key) Fail("bitstream-recovery-unit", "initial AV1 output is not a key frame");
    started_ = started_ || key;
    return key;
  }

  bool started() const { return started_; }

 private:
  enum : uint8_t {
    kSequenceHeader = 1,
    kTemporalDelimiter = 2,
    kFrameHeader = 3,
    kTileGroup = 4,
    kMetadata = 5,
    kFrame = 6,
    kRedundantFrameHeader = 7,
    kPadding = 15,
  };

  std::vector<uint8_t> sequence_header_;
  bool started_ = false;
};

}  // namespace piik::capture::windows
