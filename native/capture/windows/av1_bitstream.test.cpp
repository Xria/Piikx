#include "av1_bitstream.h"

#include <cassert>
#include <string>

using piik::capture::windows::Av1Stream;
using piik::capture::windows::GateFailure;
using Bytes = std::vector<uint8_t>;

namespace {

// OBU header: type << 3 with obu_has_size_field, then a one-byte size.
Bytes Obu(uint8_t type, Bytes payload) {
  Bytes bytes{static_cast<uint8_t>((type << 3) | 0x02), static_cast<uint8_t>(payload.size())};
  bytes.insert(bytes.end(), payload.begin(), payload.end());
  return bytes;
}

Bytes Join(std::initializer_list<Bytes> parts) {
  Bytes joined;
  for (const auto& part : parts) joined.insert(joined.end(), part.begin(), part.end());
  return joined;
}

const Bytes kDelimiter = Obu(2, {});
const Bytes kSequence = Obu(1, {0x00, 0x00, 0x00, 0x0a});
// show_existing_frame=0, frame_type=KEY, show_frame=1.
const Bytes kKey = Obu(6, {0x10, 0xaa, 0xbb});
// show_existing_frame=0, frame_type=INTER, show_frame=1.
const Bytes kInter = Obu(6, {0x30, 0xcc});

void ExpectFailure(Av1Stream& stream, Bytes bytes, const std::string& stage) {
  try {
    stream.Normalize(bytes);
    assert(false);
  } catch (const GateFailure& error) {
    assert(error.stage() == stage);
  }
}

}  // namespace

int main() {
  Av1Stream stream;
  ExpectFailure(stream, Join({kDelimiter, kInter}), "bitstream-recovery-unit");
  ExpectFailure(stream, Join({kDelimiter, kKey}), "bitstream-av1-sequence-header");
  assert(!stream.started());

  Bytes first = Join({kDelimiter, kSequence, kKey});
  const Bytes original = first;
  assert(stream.Normalize(first));
  assert(first == original && stream.started());

  Bytes inter = Join({kDelimiter, kInter});
  assert(!stream.Normalize(inter));

  // A later key frame without a sequence header receives the cached one after
  // its temporal delimiter; one without a delimiter receives it at the start.
  Bytes later = Join({kDelimiter, kKey});
  assert(stream.Normalize(later));
  assert(later == Join({kDelimiter, kSequence, kKey}));
  Bytes bare = kKey;
  assert(stream.Normalize(bare));
  assert(bare == Join({kSequence, kKey}));

  // A frame header plus tile group is also a key frame; a hidden key frame is not.
  Bytes split = Join({kDelimiter, kSequence, Obu(3, {0x10}), Obu(4, {0x01})});
  assert(stream.Normalize(split));
  Bytes hidden = Join({kDelimiter, Obu(6, {0x00, 0x01})});
  assert(!stream.Normalize(hidden));

  // Multi-byte leb128 sizes are accepted.
  Bytes padding{static_cast<uint8_t>((15 << 3) | 0x02), 0x80, 0x01};
  padding.resize(padding.size() + 128, 0);
  Bytes padded = Join({kDelimiter, kInter, padding});
  assert(!stream.Normalize(padded));

  Av1Stream checks;
  ExpectFailure(checks, Join({kDelimiter, Obu(1, {0x20, 0, 0, 0}), kKey}), "bitstream-av1-profile");
  ExpectFailure(checks, Join({kDelimiter, Obu(1, {0x08, 0, 0, 0}), kKey}), "bitstream-av1-profile");
  ExpectFailure(checks, Join({kDelimiter, Obu(8, {0x00}), kSequence, kKey}), "bitstream-av1-obu-type");
  ExpectFailure(checks, Join({kDelimiter, kSequence}), "bitstream-av1-frame");
  ExpectFailure(checks, Bytes{0xb2, 0x00}, "bitstream-av1-obu");
  ExpectFailure(checks, Bytes{0x30, 0x10}, "bitstream-av1-obu-size");
  ExpectFailure(checks, Bytes{0x32, 0x05, 0x10}, "bitstream-av1-obu-size");
  ExpectFailure(checks, Bytes{0x32, 0x80}, "bitstream-av1-obu-size");
  ExpectFailure(checks, Join({kDelimiter, Obu(6, {})}), "bitstream-av1-frame");
  // An extension byte is skipped before obu_size.
  Bytes extended{static_cast<uint8_t>((1 << 3) | 0x06), 0x00, 0x04, 0x00, 0x00, 0x00, 0x0a};
  Bytes with_extension = Join({kDelimiter, extended, kKey});
  assert(checks.Normalize(with_extension));
}
