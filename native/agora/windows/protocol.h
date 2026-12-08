#pragma once

#include <array>
#include <bit>
#include <charconv>
#include <cstdint>
#include <cstdio>
#include <map>
#include <string>
#include <string_view>
#include <type_traits>
#include <vector>

#ifdef _WIN32
#include <windows.h>
#endif

namespace piik::agora_publish {

inline void SecureZeroBytes(void* buffer, size_t size) {
#ifdef _WIN32
  if (size != 0) SecureZeroMemory(buffer, size);
#else
  auto* bytes = static_cast<volatile unsigned char*>(buffer);
  while (size-- != 0) *bytes++ = 0;
#endif
}

inline void SecureZeroString(std::string& value) {
  SecureZeroBytes(value.data(), value.size());
  value.clear();
}

enum class Type : uint8_t {
  Start = 0x01, VideoFrame, AudioPCM, RenewToken, SetPublishState, Stop,
  State = 0x81, UplinkTarget, IntraRequest, TokenWillExpire, Stats, Error, Diagnostic,
};

template <class Int>
Int ReadLE(const uint8_t* bytes) {
  using Unsigned = std::make_unsigned_t<Int>;
  uint64_t bits = 0;
  for (size_t i = 0; i < sizeof(Int); ++i) bits |= uint64_t{bytes[i]} << (8 * i);
  return std::bit_cast<Int>(static_cast<Unsigned>(bits));
}

using HeaderBytes = std::array<uint8_t, 8>;
struct Header {
  Type type{};
  uint16_t flags = 0;
  uint32_t length = 0;
};

inline HeaderBytes EncodeHeader(Type type, uint16_t flags, uint32_t length) {
  return {1, static_cast<uint8_t>(type), static_cast<uint8_t>(flags),
          static_cast<uint8_t>(flags >> 8), static_cast<uint8_t>(length),
          static_cast<uint8_t>(length >> 8), static_cast<uint8_t>(length >> 16),
          static_cast<uint8_t>(length >> 24)};
}

inline bool DecodeHeader(const HeaderBytes& bytes, Header& header) {
  header = {static_cast<Type>(bytes[1]), ReadLE<uint16_t>(&bytes[2]), ReadLE<uint32_t>(&bytes[4])};
  const uint32_t limit = header.type == Type::VideoFrame ? 8 * 1024 * 1024 : 65536;
  const uint16_t allowedFlags = header.type == Type::VideoFrame ? 1 : 0;
  return bytes[0] == 1 && (header.flags & ~allowedFlags) == 0 && header.length <= limit;
}

struct Frame {
  Header header;
  std::vector<uint8_t> payload;

  ~Frame() {
    if (header.type == Type::Start || header.type == Type::RenewToken) {
      SecureZeroBytes(payload.data(), payload.size());
    }
  }

  std::string_view json() const {
    if (payload.empty()) return {};
    return {reinterpret_cast<const char*>(payload.data()), payload.size()};
  }
};

enum class ReadResult { Frame, End, Invalid, IoError };

inline ReadResult ReadFrame(FILE* input, Frame& frame) {
  HeaderBytes bytes{};
  const auto count = std::fread(bytes.data(), 1, bytes.size(), input);
  if (count != bytes.size()) {
    if (std::ferror(input)) return ReadResult::IoError;
    return count == 0 ? ReadResult::End : ReadResult::Invalid;
  }
  if (!DecodeHeader(bytes, frame.header)) return ReadResult::Invalid;
  frame.payload.resize(frame.header.length);
  if (!frame.payload.empty() &&
      std::fread(frame.payload.data(), 1, frame.payload.size(), input) != frame.payload.size()) {
    return std::ferror(input) ? ReadResult::IoError : ReadResult::Invalid;
  }
  return ReadResult::Frame;
}

inline bool WriteFrame(FILE* output, Type type, std::string_view json) {
  if (json.size() > 65536) return false;
  const auto header = EncodeHeader(type, 0, static_cast<uint32_t>(json.size()));
  return std::fwrite(header.data(), 1, header.size(), output) == header.size() &&
         std::fwrite(json.data(), 1, json.size(), output) == json.size() &&
         std::fflush(output) == 0;
}

inline int HexDigit(char ch) {
  if (ch >= '0' && ch <= '9') return ch - '0';
  if (ch >= 'a' && ch <= 'f') return ch - 'a' + 10;
  if (ch >= 'A' && ch <= 'F') return ch - 'A' + 10;
  return -1;
}

inline void AppendJsonString(std::string& out, std::string_view value) {
  constexpr char hex[] = "0123456789abcdef";
  out += '"';
  for (unsigned char ch : value) {
    switch (ch) {
      case '"': out += "\\\""; break;
      case '\\': out += "\\\\"; break;
      default:
        if (ch < 0x20) {
          out += "\\u00";
          out += hex[ch >> 4];
          out += hex[ch & 15];
        } else {
          out += static_cast<char>(ch);
        }
    }
  }
  out += '"';
}

class JsonObject {
 public:
  bool parse(std::string_view text) {
    input_ = text;
    if (!take('{')) return false;
    if (take('}')) return atEnd();
    do {
      std::string key;
      if (!readString(key) || !take(':')) return false;
      auto [entry, inserted] = fields_.try_emplace(key);
      if (!inserted || !readValue(entry->second)) return false;
    } while (take(','));
    return take('}') && atEnd();
  }

  const std::string* string(std::string_view key) const {
    const auto it = fields_.find(key);
    return it != fields_.end() && it->second.kind == Kind::String ? &it->second.text : nullptr;
  }

  template <class Int>
  bool integer(std::string_view key, Int& result) const {
    const auto it = fields_.find(key);
    if (it == fields_.end() || it->second.kind != Kind::Integer) return false;
    const auto& text = it->second.text;
    const auto end = text.data() + text.size();
    const auto parsed = std::from_chars(text.data(), end, result);
    return parsed.ec == std::errc{} && parsed.ptr == end;
  }

  bool boolean(std::string_view key, bool& result) const {
    const auto it = fields_.find(key);
    if (it == fields_.end() || it->second.kind != Kind::Boolean) return false;
    result = it->second.text == "true";
    return true;
  }

 private:
  enum class Kind { String, Integer, Boolean };
  struct Value {
    Kind kind = Kind::String;
    std::string text;
    ~Value() { SecureZeroString(text); }
  };

  void whitespace() {
    const auto next = input_.find_first_not_of(" \r\n\t");
    input_.remove_prefix(next == std::string_view::npos ? input_.size() : next);
  }

  bool take(char ch) {
    whitespace();
    if (input_.empty() || input_.front() != ch) return false;
    input_.remove_prefix(1);
    return true;
  }

  bool atEnd() {
    whitespace();
    return input_.empty();
  }

  bool readHex4(uint32_t& code) {
    if (input_.size() < 4) return false;
    code = 0;
    for (char ch : input_.substr(0, 4)) {
      const int digit = HexDigit(ch);
      if (digit < 0) return false;
      code = (code << 4) | static_cast<uint32_t>(digit);
    }
    input_.remove_prefix(4);
    return true;
  }

  bool readUnicode(std::string& out) {
    uint32_t code;
    if (!readHex4(code)) return false;
    if (code >= 0xd800 && code <= 0xdbff) {
      if (!input_.starts_with("\\u")) return false;
      input_.remove_prefix(2);
      uint32_t low;
      if (!readHex4(low) || low < 0xdc00 || low > 0xdfff) return false;
      code = 0x10000 + ((code - 0xd800) << 10) + (low - 0xdc00);
    } else if (code >= 0xdc00 && code <= 0xdfff) {
      return false;
    }
    if (code < 0x80) {
      out += static_cast<char>(code);
    } else {
      const int continuation = code < 0x800 ? 1 : (code < 0x10000 ? 2 : 3);
      constexpr uint32_t lead[] = {0, 0xc0, 0xe0, 0xf0};
      out += static_cast<char>(lead[continuation] | (code >> (6 * continuation)));
      for (int i = continuation - 1; i >= 0; --i) {
        out += static_cast<char>(0x80 | ((code >> (6 * i)) & 0x3f));
      }
    }
    return true;
  }

  bool readString(std::string& out) {
    if (!take('"')) return false;
    // Reserve once so decoding never frees a buffer holding partial credentials.
    size_t end = 0;
    while (end < input_.size() && input_[end] != '"') {
      if (input_[end++] == '\\' && end < input_.size()) ++end;
    }
    if (end == input_.size()) return false;
    out.reserve(end);
    while (!input_.empty()) {
      const auto ch = static_cast<unsigned char>(input_.front());
      input_.remove_prefix(1);
      if (ch == '"') return true;
      if (ch < 0x20) return false;
      if (ch != '\\') {
        out += static_cast<char>(ch);
        continue;
      }
      if (input_.empty()) return false;
      const char escape = input_.front();
      input_.remove_prefix(1);
      switch (escape) {
        case '"': case '\\': case '/': out += escape; break;
        case 'b': out += '\b'; break;
        case 'f': out += '\f'; break;
        case 'n': out += '\n'; break;
        case 'r': out += '\r'; break;
        case 't': out += '\t'; break;
        case 'u': if (!readUnicode(out)) return false; break;
        default: return false;
      }
    }
    return false;
  }

  bool readValue(Value& value) {
    whitespace();
    if (input_.empty()) return false;
    if (input_.front() == '"') return readString(value.text);
    for (const std::string_view boolean : {"true", "false"}) {
      if (input_.starts_with(boolean)) {
        value.kind = Kind::Boolean;
        value.text = boolean;
        input_.remove_prefix(boolean.size());
        return true;
      }
    }
    const size_t first = input_.front() == '-' ? 1 : 0;
    const auto last = input_.find_first_not_of("0123456789", first);
    const auto count = last == std::string_view::npos ? input_.size() : last;
    if (count == first || (count > first + 1 && input_[first] == '0')) return false;
    value.kind = Kind::Integer;
    value.text = input_.substr(0, count);
    input_.remove_prefix(count);
    return true;
  }

  std::map<std::string, Value, std::less<>> fields_;
  std::string_view input_;
};

class JsonWriter {
 public:
  void add(std::string_view name, std::string_view value) {
    key(name);
    AppendJsonString(out_, value);
  }

  template <class Number>
    requires std::is_arithmetic_v<Number>
  void add(std::string_view name, Number number) {
    key(name);
    if constexpr (std::is_same_v<Number, bool>) {
      out_ += number ? "true" : "false";
    } else {
      char digits[64];
      const auto converted = std::to_chars(digits, digits + sizeof digits, number);
      out_.append(digits, converted.ptr);
    }
  }

  std::string_view finish() {
    out_ += '}';
    return out_;
  }

 private:
  void key(std::string_view name) {
    if (out_.size() > 1) out_ += ',';
    AppendJsonString(out_, name);
    out_ += ':';
  }

  std::string out_ = "{";
};

}  // namespace piik::agora_publish
