#pragma once

#include "capture_error.h"
#include "capture_output.h"
#include "video_bounds.h"

#include <d3d11.h>
#include <wincodec.h>
#include <wrl/client.h>

#include <condition_variable>
#include <cstring>
#include <new>
#include <optional>
#include <thread>
#include <utility>
#include <vector>

namespace piik::capture::windows {

// Request and Poll belong to the capture thread, which owns the immediate
// context. The worker receives only CPU pixels and owns WIC and the reply.
class CaptureSnapshot final {
 public:
  CaptureSnapshot(ID3D11Device* device, ProtocolWriter& writer)
      : device_(device), writer_(writer), worker_([this]() { Run(); }) {
    device_->GetImmediateContext(&context_);
  }

  ~CaptureSnapshot() { Stop(); Join(); }

  void Request(UINT64 sequence, ID3D11Texture2D* source = nullptr,
               UINT width = 0, UINT height = 0, bool hdr = false) {
    if (last_sequence_ && sequence <= *last_sequence_) return;
    last_sequence_ = sequence;
    {
      std::lock_guard<std::mutex> lock(mutex_);
      if (busy_ || stopping_) return;
      busy_ = true;
    }
    readback_.emplace();
    readback_->sequence = sequence;
    if (!source || !PrepareStaging(source, width, height)) {
      SubmitReadback();
      return;
    }

    readback_->width = static_cast<UINT16>(width);
    readback_->height = static_cast<UINT16>(height);
    readback_->hdr = hdr;
    const D3D11_BOX crop{0, 0, 0, width, height, 1};
    context_->CopySubresourceRegion(staging_.Get(), 0, 0, 0, 0, source, 0, &crop);
    // Submit the copy even if a quiet source issues no more GPU commands.
    context_->Flush();
  }

  void Poll() {
    if (!readback_) return;
    D3D11_MAPPED_SUBRESOURCE mapped{};
    const HRESULT result = context_->Map(staging_.Get(), 0, D3D11_MAP_READ,
                                         D3D11_MAP_FLAG_DO_NOT_WAIT, &mapped);
    if (result == DXGI_ERROR_WAS_STILL_DRAWING) return;
    if (SUCCEEDED(result)) {
      const UINT stride = readback_->width * 4u;
      const auto* row = static_cast<const BYTE*>(mapped.pData);
      try {
        readback_->pixels.resize(stride * readback_->height);
        for (UINT y = 0; y < readback_->height; ++y) {
          std::memcpy(readback_->pixels.data() + y * stride, row + y * mapped.RowPitch, stride);
        }
      } catch (const std::bad_alloc&) {
        // An empty pixel buffer produces the same reply as an unavailable frame.
      }
      context_->Unmap(staging_.Get(), 0);
    }
    SubmitReadback();
  }

  void Stop() {
    {
      std::lock_guard<std::mutex> lock(mutex_);
      stopping_ = true;
    }
    ready_.notify_one();
  }

  void Join() {
    if (!worker_.joinable()) return;
    // As with output workers, cancel synchronous pipe writes during shutdown.
    while (WaitForSingleObject(worker_.native_handle(), 10) == WAIT_TIMEOUT) {
      CancelSynchronousIo(worker_.native_handle());
    }
    worker_.join();
  }

 private:
  struct Image final {
    UINT64 sequence = 0;
    UINT16 width = 0;
    UINT16 height = 0;
    bool hdr = false;
    std::vector<BYTE> pixels;
  };

  bool PrepareStaging(ID3D11Texture2D* source, UINT width, UINT height) {
    D3D11_TEXTURE2D_DESC source_description{};
    source->GetDesc(&source_description);
    if (width == 0 || height == 0 || width > kMaxVideoDimension || height > kMaxVideoDimension ||
        width > source_description.Width || height > source_description.Height ||
        source_description.Format != DXGI_FORMAT_B8G8R8A8_UNORM || source_description.SampleDesc.Count != 1) {
      return false;
    }
    D3D11_TEXTURE2D_DESC description{};
    if (staging_) {
      staging_->GetDesc(&description);
      if (description.Width == width && description.Height == height) return true;
      staging_.Reset();
    }
    description.Width = width;
    description.Height = height;
    description.MipLevels = description.ArraySize = 1;
    description.Format = DXGI_FORMAT_B8G8R8A8_UNORM;
    description.SampleDesc.Count = 1;
    description.Usage = D3D11_USAGE_STAGING;
    description.CPUAccessFlags = D3D11_CPU_ACCESS_READ;
    return SUCCEEDED(device_->CreateTexture2D(&description, nullptr, &staging_));
  }

  void SubmitReadback() {
    {
      std::lock_guard<std::mutex> lock(mutex_);
      work_ = std::move(readback_);
    }
    readback_.reset();
    ready_.notify_one();
  }

  static std::vector<BYTE> EncodePng(Image& image) {
    using Microsoft::WRL::ComPtr;
    ComPtr<IWICImagingFactory> factory;
    Check(CoCreateInstance(CLSID_WICImagingFactory, nullptr, CLSCTX_INPROC_SERVER,
                          IID_PPV_ARGS(&factory)), "snapshot-wic");
    ComPtr<IStream> stream;
    Check(CreateStreamOnHGlobal(nullptr, TRUE, &stream), "snapshot-stream");
    ComPtr<IWICBitmapEncoder> encoder;
    Check(factory->CreateEncoder(GUID_ContainerFormatPng, nullptr, &encoder), "snapshot-png-encoder");
    Check(encoder->Initialize(stream.Get(), WICBitmapEncoderNoCache), "snapshot-png-init");
    ComPtr<IWICBitmapFrameEncode> frame;
    Check(encoder->CreateNewFrame(&frame, nullptr), "snapshot-png-frame");
    Check(frame->Initialize(nullptr), "snapshot-png-frame-init");
    Check(frame->SetSize(image.width, image.height), "snapshot-png-size");
    WICPixelFormatGUID format = GUID_WICPixelFormat32bppBGRA;
    Check(frame->SetPixelFormat(&format), "snapshot-png-format");
    if (format != GUID_WICPixelFormat32bppBGRA) return {};
    // Supply raw BGRA without adding a color context or gamma metadata.
    Check(frame->WritePixels(image.height, image.width * 4u, static_cast<UINT>(image.pixels.size()),
                            image.pixels.data()), "snapshot-png-pixels");
    Check(frame->Commit(), "snapshot-png-frame-commit");
    Check(encoder->Commit(), "snapshot-png-commit");

    STATSTG stat{};
    Check(stream->Stat(&stat, STATFLAG_NONAME), "snapshot-png-length");
    if (stat.cbSize.QuadPart == 0 || stat.cbSize.QuadPart > kMaxSnapshotBytes) return {};
    const auto size = static_cast<ULONG>(stat.cbSize.QuadPart);
    std::vector<BYTE> png(size);
    Check(stream->Seek({}, STREAM_SEEK_SET, nullptr), "snapshot-png-seek");
    ULONG received = 0;
    Check(stream->Read(png.data(), size, &received), "snapshot-png-read");
    if (received != size) return {};
    return png;
  }

  void Run() {
    const bool apartment = SUCCEEDED(CoInitializeEx(nullptr, COINIT_MULTITHREADED));
    for (;;) {
      Image image;
      {
        std::unique_lock<std::mutex> lock(mutex_);
        ready_.wait(lock, [this]() { return stopping_ || work_.has_value(); });
        if (stopping_) break;
        image = std::move(*work_);
        work_.reset();
      }

      std::vector<BYTE> png;
      if (apartment && !image.pixels.empty()) {
        try {
          png = EncodePng(image);
        } catch (const std::exception&) {
          // WIC and allocation failures are local to this snapshot request.
        }
      }
      {
        std::lock_guard<std::mutex> lock(mutex_);
        if (stopping_) break;
      }
      (void)writer_.WriteSnapshot(image.sequence, image.hdr, image.width, image.height,
                                  png.data(), static_cast<DWORD>(png.size()));
      {
        std::lock_guard<std::mutex> lock(mutex_);
        busy_ = false;
      }
    }
    if (apartment) CoUninitialize();
  }

  ID3D11Device* const device_;
  ProtocolWriter& writer_;
  Microsoft::WRL::ComPtr<ID3D11DeviceContext> context_;
  Microsoft::WRL::ComPtr<ID3D11Texture2D> staging_;
  std::optional<UINT64> last_sequence_;
  std::optional<Image> readback_;
  std::mutex mutex_;
  std::condition_variable ready_;
  std::optional<Image> work_;
  bool busy_ = false;
  bool stopping_ = false;
  std::thread worker_;
};

}  // namespace piik::capture::windows
