#include "capture_control.h"
#include "capture_snapshot.h"

#include <array>
#include <cassert>
#include <chrono>
#include <cstring>
#include <future>
#include <random>
#include <thread>
#include <vector>

namespace {

using Microsoft::WRL::ComPtr;
using piik::capture::CaptureControls;
using piik::capture::ProtocolWriter;
using piik::capture::windows::CaptureSnapshot;
using piik::capture::windows::Check;

constexpr UINT64 kSequence = 0xfedcba9876543210ull;

struct Pipe final {
  HANDLE input = nullptr;
  HANDLE output = nullptr;

  Pipe() { assert(CreatePipe(&input, &output, nullptr, 4096)); }
  ~Pipe() { CloseHandle(input); CloseHandle(output); }

  DWORD Available() const {
    DWORD available = 0;
    assert(PeekNamedPipe(input, nullptr, 0, nullptr, &available, nullptr));
    return available;
  }

  void WaitFor(DWORD size, CaptureSnapshot& snapshot) const {
    const auto deadline = std::chrono::steady_clock::now() + std::chrono::seconds(2);
    while (Available() < size) {
      assert(std::chrono::steady_clock::now() < deadline);
      snapshot.Poll();
      std::this_thread::sleep_for(std::chrono::milliseconds(1));
    }
  }

  void Read(BYTE* bytes, DWORD size, CaptureSnapshot& snapshot) const {
    WaitFor(size, snapshot);
    DWORD read = 0;
    assert(ReadFile(input, bytes, size, &read, nullptr) && read == size);
  }
};

UINT32 ReadBE(const BYTE* bytes, size_t size) {
  UINT32 value = 0;
  for (size_t index = 0; index < size; ++index) value = (value << 8) | bytes[index];
  return value;
}

DWORD ReadHeader(const Pipe& pipe, CaptureSnapshot& snapshot, UINT64 sequence,
                 UINT16 width, UINT16 height, bool hdr) {
  std::array<BYTE, 32> header{};
  pipe.Read(header.data(), static_cast<DWORD>(header.size()), snapshot);
  assert(std::memcmp(header.data(), "SMED", 4) == 0);
  assert(header[4] == 2 && header[5] == 8 && header[6] == (hdr ? 1 : 0) && header[7] == 0);
  for (size_t index = 0; index < 8; ++index) {
    assert(header[8 + index] == static_cast<BYTE>(sequence >> (8 * index)));
    assert(header[16 + index] == 0);
  }
  assert(ReadBE(header.data() + 24, 2) == width && ReadBE(header.data() + 26, 2) == height);
  return ReadBE(header.data() + 28, 4);
}

ComPtr<ID3D11Texture2D> UploadBgra(ID3D11Device* device, UINT width, UINT height, const BYTE* pixels) {
  D3D11_TEXTURE2D_DESC description{};
  description.Width = width;
  description.Height = height;
  description.MipLevels = description.ArraySize = 1;
  description.Format = DXGI_FORMAT_B8G8R8A8_UNORM;
  description.SampleDesc.Count = 1;
  description.Usage = D3D11_USAGE_DEFAULT;
  const D3D11_SUBRESOURCE_DATA source{pixels, width * 4, 0};
  ComPtr<ID3D11Texture2D> texture;
  Check(device->CreateTexture2D(&description, &source, &texture), "fixture-upload-bgra");
  return texture;
}

void CheckCroppedPng(ID3D11Device* device) {
  constexpr UINT width = 5, height = 3;
  constexpr UINT padded_width = 8, padded_height = 6;
  constexpr std::array<BYTE, 4> red{0, 0, 255, 255}, green{0, 255, 0, 128},
      blue{255, 0, 0, 192}, white{255, 255, 255, 64}, padding{17, 23, 42, 255};
  constexpr std::array blocks{std::array{red, green}, std::array{blue, white}};
  std::array<BYTE, padded_width * padded_height * 4> pixels{};
  std::vector<BYTE> expected;
  for (UINT y = 0; y < padded_height; ++y) {
    for (UINT x = 0; x < padded_width; ++x) {
      const bool visible = x < width && y < height;
      const auto& color = visible ? blocks[y >= 2][x >= 2] : padding;
      std::memcpy(pixels.data() + (y * padded_width + x) * 4, color.data(), color.size());
      if (visible) expected.insert(expected.end(), color.begin(), color.end());
    }
  }
  auto texture = UploadBgra(device, padded_width, padded_height, pixels.data());
  Pipe pipe;
  ProtocolWriter writer(pipe.output);
  CaptureSnapshot snapshot(device, writer);
  snapshot.Request(kSequence, texture.Get(), width, height, true);
  snapshot.Request(kSequence);
  snapshot.Request(kSequence + 1);
  const DWORD size = ReadHeader(pipe, snapshot, kSequence, width, height, true);
  assert(size > 8 && size < 4096);
  std::vector<BYTE> png(size);
  pipe.Read(png.data(), size, snapshot);
  snapshot.Stop();
  snapshot.Join();
  assert(pipe.Available() == 0);

  ComPtr<IWICImagingFactory> factory;
  Check(CoCreateInstance(CLSID_WICImagingFactory, nullptr, CLSCTX_INPROC_SERVER,
                        IID_PPV_ARGS(&factory)), "fixture-wic");
  ComPtr<IWICStream> stream;
  Check(factory->CreateStream(&stream), "fixture-wic-stream");
  Check(stream->InitializeFromMemory(png.data(), size), "fixture-wic-memory");
  ComPtr<IWICBitmapDecoder> decoder;
  Check(factory->CreateDecoderFromStream(stream.Get(), nullptr, WICDecodeMetadataCacheOnLoad,
                                        &decoder), "fixture-wic-decode");
  GUID container{};
  Check(decoder->GetContainerFormat(&container), "fixture-wic-container");
  assert(container == GUID_ContainerFormatPng);
  ComPtr<IWICBitmapFrameDecode> frame;
  Check(decoder->GetFrame(0, &frame), "fixture-wic-frame");
  UINT decoded_width = 0, decoded_height = 0;
  Check(frame->GetSize(&decoded_width, &decoded_height), "fixture-wic-size");
  assert(decoded_width == width && decoded_height == height);
  ComPtr<IWICFormatConverter> bgra;
  Check(factory->CreateFormatConverter(&bgra), "fixture-wic-converter");
  Check(bgra->Initialize(frame.Get(), GUID_WICPixelFormat32bppBGRA, WICBitmapDitherTypeNone,
                        nullptr, 0, WICBitmapPaletteTypeCustom), "fixture-wic-bgra");
  std::vector<BYTE> decoded(expected.size());
  Check(bgra->CopyPixels(nullptr, width * 4, static_cast<UINT>(decoded.size()), decoded.data()),
        "fixture-wic-pixels");
  assert(decoded == expected);
}

void CheckEmptySnapshot(ID3D11Device* device) {
  Pipe pipe;
  ProtocolWriter writer(pipe.output);
  CaptureSnapshot snapshot(device, writer);
  const auto control = CaptureControls::Parse("S 18446744073709551615");
  assert(control.kind == 'S' && control.sequence == UINT64_MAX);
  snapshot.Request(control.sequence);
  assert(ReadHeader(pipe, snapshot, control.sequence, 0, 0, false) == 0);
}

void CheckShutdownWithBlockedWrite(ID3D11Device* device) {
  constexpr UINT width = 256, height = 256;
  std::vector<BYTE> pixels(width * height * 4);
  std::mt19937 random(42);
  for (auto& byte : pixels) byte = static_cast<BYTE>(random());
  auto texture = UploadBgra(device, width, height, pixels.data());
  Pipe pipe;
  ProtocolWriter writer(pipe.output);
  CaptureSnapshot snapshot(device, writer);
  snapshot.Request(kSequence, texture.Get(), width, height);
  const DWORD size = ReadHeader(pipe, snapshot, kSequence, width, height, false);
  assert(size > 4096);
  // NPFS can report the entire pending write. Leave the payload unread and
  // require shutdown to finish while no reader is draining the pipe.
  pipe.WaitFor(1, snapshot);
  auto shutdown = std::async(std::launch::async, [&]() {
    writer.Stop();
    snapshot.Stop();
    snapshot.Join();
  });
  assert(shutdown.wait_for(std::chrono::seconds(2)) == std::future_status::ready);
  shutdown.get();
}

}  // namespace

int main() {
  Check(CoInitializeEx(nullptr, COINIT_MULTITHREADED), "fixture-com");
  ComPtr<ID3D11Device> device;
  Check(D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_WARP, nullptr, 0, nullptr, 0,
                         D3D11_SDK_VERSION, &device, nullptr, nullptr), "fixture-warp");
  CheckCroppedPng(device.Get());
  CheckEmptySnapshot(device.Get());
  CheckShutdownWithBlockedWrite(device.Get());
  device.Reset();
  CoUninitialize();
}
