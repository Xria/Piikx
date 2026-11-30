# One-To-One Picture Quality

[中文](./one-to-one-quality.zh-CN.md). Change both versions together.

Private-branch review: 2026-11-27, `my-piik-v2.5.3`. Scenario: one Host, one
Viewer, direct P2P, 1080p60, ample local bandwidth. Reported symptoms were
unused bandwidth, a soft picture during motion, 20–40 decoded fps on both
Browser and App capture, and the H.264/VP8-only codec set.
[Media quality](../standards/media-quality.md) owns current behavior;
[TODO](../todo.md) owns the open items below. This file keeps the code-derived
findings and the reproduction method. No physical measurement has been made.

## Findings

The product defaults target one Host and up to 20 Viewers on limited home
uplinks with shared encoded outputs. Each finding below is a point where that
target works against the one-to-one, quality-first case.

| Finding | Effect | State |
| --- | --- | --- |
| Native original output fixed at the Host ceiling | Unused bandwidth and half-size picture after any shortfall | Addressed by **One-to-one quality** |
| Low bitrate presets | Soft motion; QP-driven downscaling | Ceilings raised |
| QP scaler with `balanced` | Resolution reduction during motion | Setting guidance |
| Fixed two-second keyframe interval | Periodic CBR quality dips and bursts | Open, unmeasured |
| Constrained Baseline only | Lower coding efficiency | Windows High and Browser High preference implemented |
| Main-thread Browser frame pipe | Possible Browser capture frame loss | Open hypothesis |
| Browser Auto falling back to VP8 | CPU-bound 1080p60 | Setting guidance |
| H.264/VP8 codec set | No AV1/VP9 efficiency | Open |
| 4:2:0 chroma on every path | Soft thin coloured text and lines | Open; Native 4:4:4 spike proposed |

### Native shared outputs

Native capture produced an original output and a half-size output
(`ScreenShareOutputs` in `internal/app/nativecapture/stream.go`). Only the lowest
output was rate-controlled (`SetLowestLayerRateControlled`). The original
encoder kept `outputBitrates[1]`, the Host ceiling, because `planGroups` in
`internal/app/mediaedge/groups.go` adjusts only group slots. A lower-layer
demand is capped at `Layers[0].Bitrate`, a quarter of the ceiling.

With one Viewer, an estimate below the original output's rate therefore moved
the Viewer to 960x540 at no more than a quarter of the ceiling. The estimate
could remain far higher than the delivered rate until a probe recovered the
original layer, and a link slightly below the ceiling could stay at the
half-size output. This was inferred from code, not observed in a trace.

The repair reuses the existing single-rendition path (`source.go`), which
already follows the largest remote demand at the original size and is covered by
`TestSingleRenditionFollowsSharedRemoteBudget`. All three platform helpers
already accept one output and per-output bitrate control. A second Viewer shares
that rendition, so the choice is opt-in rather than a new default.

The packet pacer's 4096-packet window (`encoded.MaxPacketWindow`) was checked
and does not limit higher bitrates.

### Bitrate ceilings and adaptation

At the previous 8 Mbps 1080p60 ceiling, the average frame budget was about
16.7 KB. The recorded scene-change access units were 170–182 KB
([H264 burst evidence](./webrtc-encoder-pool.md#h264-burst-and-recovery)). Native
H.264 uses WebRTC's default `ScalingSettings(24, 37)`; with `balanced`, a
sustained high QP reduces resolution. A sufficient ceiling avoids that pressure.
`maintain-resolution` keeps resolution at the cost of frame rate.

### Keyframe interval

Windows H.264 (`gop_frames()` in `native/capture/windows/h264_encoder.h`), the
VP8 helper and the Linux helper use a two-second interval. WebRTC's own encoders
send keyframes on request. Under CBR, periodic IDR frames reduce the following
frames' budget. The measured 170 KB bursts were non-IDR pictures, so this is a
separate, unmeasured cost. Recovery paths already request keyframes; a longer
interval would expose any path that currently depends on the periodic IDR.

### H.264 profile

Capture, SDP (`H264ProfileLevelID` in `internal/app/mediaedge/engine.go`),
receive and relay validation required Constrained Baseline, and Browser senders
kept Chrome's codec order, which normally negotiates a Baseline profile. The
[profile comparison](./native-client-media.md#profile-and-parameter-comparison)
measured Main/High 0.7–1.1 dB PSNR above Baseline at equal bitrate on NVIDIA.

The private branch now admits Main and High in one shared envelope
(`encoded.H264ProfileLevel`, mirrored by the Windows helper and the Browser
App-viewer preflight). Windows requests High with zero B pictures and keeps
Constrained Baseline for an MFT that rejects High; its existing live timestamp
check rejects any reordering output. Native sources declare `640034`, and Native
receivers register High and Constrained Baseline. Because both are forwardable,
receiver renegotiation now compares the negotiated profile explicitly. Browser
senders sort High before Main before the Baseline family. Linux and macOS
encoders still produce Constrained Baseline, which decodes under the High
declaration. A Safari-style Constrained High (`640c`) offer still negotiates
Constrained Baseline with a Native receiver because Pion matches profiles
literally. The picture gain has not been measured on the target machine.

### Browser capture pipe

Display capture sends each frame through `MediaStreamTrackProcessor` →
JavaScript stream → `MediaStreamTrackGenerator` on the page thread with
`maxBufferSize: 1` (`src/client/media/sender-video-track.ts`). At 60 fps, page
work such as rendering, stats polling or garbage collection can drop frames.
This matches the open low-motion-FPS TODO but has not been reproduced. A Worker
could run the same pipe without changing its isolation purpose.

### Codec set

Browser codec preference (`src/client/webrtc/video-codec.ts`), the SFU
publication enum and the Native receiver accept only H.264 and VP8. AV1 would
need the existing actual-sender probe so that software AV1 without hardware
cannot pass at 1080p60, plus an explicit policy for App Viewers and relays. A
Browser-to-Browser P2P subset is smaller than Native AV1 encoding, which also
needs a Media Foundation AV1 encoder, Go packetization and relay decoding.

### Chroma sampling

Every video path is 4:2:0. Windows native capture scales the WGC BGRA frame and
converts it to NV12, BT.601 limited range, in one D3D11 video-processor pass
(`FrameConverter` in `native/capture/windows/main.cpp`, `capture_color.h`). The
H.264 MFT, the VP8 helper and the relay's H.264 decoder (`h264_decoder.h`) all
exchange NV12. Browser capture leaves the format to the Browser encoder, also
4:2:0. Halving chroma resolution in both directions softens thin coloured text
and lines, mostly in static content. It does not lower frame rate or cause motion
blur; those follow bitrate and adaptation.

A probe on 2026-12-01 (RTX 3080, driver 621.14, Windows 11 26300) found:

- The only hardware H.264 MFT, NVIDIA's, registers NV12, a planar 4:2:0 format
  and an RGB input. It accepts High (`MF_MT_MPEG2_PROFILE` 100) and rejects
  High 4:4:4 Predictive (244) with `MF_E_INVALIDMEDIATYPE`. Media Foundation
  cannot produce 4:4:4 on this machine.
- Chrome and Edge 158 receivers advertise H.264 `f4001f` (High 4:4:4
  Predictive), VP9 profile 1 and AV1 profile 1. Their senders advertise none of
  these, so Browser capture cannot send 4:4:4; a Browser Viewer can receive it
  from a Native sender.
- Media Capabilities reported the decode as smooth. NVDEC decodes H.264 only as
  4:2:0, so expect software decoding and measure its time at 1080p60.

| Route | Encoder | Assessment |
| --- | --- | --- |
| H.264 High 4:4:4 from Windows Native | NVENC API from the driver (`nvEncodeAPI64.dll`), not Media Foundation | Most direct. NVIDIA lists H.264 4:4:4 encoding for this GPU generation; not yet verified here |
| VP9 profile 1 | libvpx software | CPU-bound at 1080p60 4:4:4; needs VP9 in capture, SFU publication and relays |
| AV1 profile 1 | Software only; RTX 3080 has no AV1 encoder | Not real-time at 1080p60 |
| HEVC 4:4:4 | — | Browsers receive only H.265 profiles 1 and 2 |

The NVENC route needs:

- a second Windows encoder backend behind the existing encoder interface;
- a BGRA output from the converter for that encoder;
- an explicit change to the H.264 envelope in
  [media quality](../standards/media-quality.md), which excludes 4:4:4 today;
- `f4` registration in SDP, receive and validation;
- a policy for relays, since the relay's Media Foundation decoder emits only
  NV12. 4:4:4 would be limited to the one-to-one single output forwarded without
  decoding (no App relay, half-size derivation or Browser-assisted fanout) unless
  relays gain another decoder;
- a capability-gated startup choice;
- the NVENC header license.

4:4:4 also needs more bits for the same quality, so with bitrate the main motion
limit it should stay a text-clarity choice.

Before implementing, a spike should:

1. Query NVENC 4:4:4 support and encode captured frames to a file.
2. Send them over loopback with Pion to Chrome.
3. Compare decode time and coloured-text detail at equal bitrate.

## Layer Diagnosis

Picture flows Host to Viewer; feedback flows back. Compare the same time window
on each layer and find the first one below the target:

| Observation | Owner to inspect |
| --- | --- |
| Capture FPS already low | Source content, WGC or Browser capture, GPU load |
| Capture high, encode FPS low or encode time high | Scaling, GPU readback, CPU, encoder implementation |
| Estimate and target fall before the picture softens | RTT, loss, send queue, allocation |
| Target recovers but encoded size or rate does not | Encoder adaptation recovery |
| Full size and FPS but motion still soft | Effective bitrate and content complexity |
| Host output healthy, Viewer decode worse | Send queue, UDP path, jitter buffer, decode time |

## Reproduction

Enable Debug before sharing: **Debug launch** in the App mode selector, and
**Help → Debug** on the Viewer page. Use **Privacy mode** routing (P2P only). Play the same
clip each run: 30 s static, 60 s fast motion, 30 s static. Export the Host and
Viewer **Web report** and the App ZIP (`D`) after every run; Browser history is
bounded to about 8 MiB.

Change one variable per run:

| Run | Capture | Codec | Output / encoder | Bitrate | Degradation |
| --- | --- | --- | --- | --- | --- |
| N1 | App | H264 | Layered, prefer speed | 20 Mbps preset | Balanced |
| N2 | App | H264 | One-to-one, prefer speed | 20 Mbps | Balanced |
| N3 | App | H264 | One-to-one, prefer speed | 20 Mbps | Clarity |
| N4 | App | H264 | One-to-one, prefer quality | 20 Mbps | Clarity |
| B1 | Browser | Auto | — | 20 Mbps | Balanced |
| B2 | Browser | H264 | — | 20 Mbps | Clarity |

For Browser runs, turn off **Auto topology tuning** so H.264 does not hand off to
App fanout. Use `min(20 Mbps, 0.6 × measured upload)` for remote Viewers.

Summarize one run's exports:

```powershell
node scripts/debug-layer-summary.mjs --timeline N2-host.json N2-viewer.json N2-app.zip
```

The script reports per two-second sample the native encoder input/encode FPS,
size, target and actual rate, QP, limitation and adaptation counts, and each
WebRTC frame-drop reason separately (`dropRate` is the FrameDropper reacting to
encoder output above target); native transport target, queued packets and
pacer drops; Browser source/encode/send FPS, rate,
estimate, QP and limitation; Viewer receive/decode FPS, jitter buffer, freezes
and loss. It then counts the first layer below `--threshold` (default 50) in
each window. Missing counters stay unknown. It was checked against synthetic
reports built from the current export fields, not a real export.
