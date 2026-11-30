# 一对一画质

[English](./one-to-one-quality.md)。本文是英文版的中文译本，两者同步修改。

私有分支审查：2026-11-27，`my-piik-v2.5.3`。场景：一个分享者、一个观看者、
直连 P2P、1080p60、本地带宽充足。反馈的现象有四个：带宽用不满；运动时画面发糊；
浏览器采集和 App 采集的解码帧率都只有 20–40 fps；编码只有 H.264/VP8 两种。
[媒体质量](../standards/media-quality.md)规定当前行为，[TODO](../todo.md)
管理下列未完成事项。本文保存从代码推导出的结论和复现方法，尚未做过实机测量。

## 结论

产品默认面向的场景是：一个分享者、最多 20 个观看者、家庭上行有限、多人共用同一组编码输出。
下表每一项都是这一默认与"一对一、画质优先"相冲突的地方。

| 结论 | 影响 | 状态 |
| --- | --- | --- |
| 原生原始输出固定在分享者码率上限 | 带宽用不满；只要带宽稍有不足就切到半尺寸画面 | 已由 **一对一画质** 解决 |
| 码率预设偏低 | 运动发糊；QP 过高触发降分辨率 | 已提高上限 |
| `balanced`（均衡）下的 QP 缩放 | 运动时分辨率下降 | 通过设置建议处理 |
| 固定 2 秒关键帧间隔 | CBR 下周期性画质下降和突发流量 | 未处理，未测量 |
| 只支持 Constrained Baseline | 编码效率偏低 | 已实现 Windows 原生 High 和浏览器 High 优先 |
| 浏览器帧管道运行在页面主线程 | 浏览器采集可能丢帧 | 待验证的假设 |
| 浏览器"自动"编码退回 VP8 | 1080p60 受 CPU 限制 | 通过设置建议处理 |
| 只有 H.264/VP8 | 无法获得 AV1/VP9 的效率 | 未处理 |
| 所有路径都是 4:2:0 色度 | 细小彩色文字和线条发虚 | 未处理；建议先做原生 4:4:4 验证 |

### 原生共享输出

原生采集原先产生一路原始尺寸输出和一路半尺寸输出（`internal/app/nativecapture/stream.go`
中的 `ScreenShareOutputs`），且只有最低一路受码率控制（`SetLowestLayerRateControlled`）。
原始尺寸编码器一直使用 `outputBitrates[1]`，即分享者的码率上限，因为
`internal/app/mediaedge/groups.go` 中的 `planGroups` 只调整分组槽位。低层的需求被限制在
`Layers[0].Bitrate`，即上限的四分之一。

因此在只有一个观看者时，只要带宽估计低于原始输出的码率，观看者就会被切到 960x540，
码率不超过上限的四分之一。在探测把原始层恢复之前，带宽估计可能远高于实际送达的码率；
链路只比上限略低时，也可能一直停在半尺寸输出。这一点由代码推断，未在实际记录中观察到。

修复复用了已有的单路输出路径（`source.go`）。它本来就按最大的远端需求、以原始尺寸调整码率，
并由 `TestSingleRenditionFollowsSharedRemoteBudget` 覆盖。三个平台的采集程序都已支持单路输出
和逐路码率控制。第二个观看者会共用这一路，所以它是可选项，而不是新的默认值。

已检查数据包发送节奏器的 4096 包窗口（`encoded.MaxPacketWindow`），它不会限制更高的码率。

### 码率上限与自适应

在原先 1080p60 的 8 Mbps 上限下，平均每帧预算约 16.7 KB，而记录到的场景切换访问单元为
170–182 KB（[H264 突发证据](./webrtc-encoder-pool.md#h264-burst-and-recovery)）。原生 H.264
使用 WebRTC 默认的 `ScalingSettings(24, 37)`；在 `balanced` 下，QP 持续偏高会降低分辨率。
足够的码率上限可以避免这种压力。`maintain-resolution`（清晰）保留分辨率，代价是帧率。

### 关键帧间隔

Windows H.264（`native/capture/windows/h264_encoder.h` 中的 `gop_frames()`）、VP8 采集程序
和 Linux 采集程序都使用 2 秒间隔，而 WebRTC 自带的编码器只在收到请求时发送关键帧。
在 CBR 下，周期性 IDR 帧会挤占后续帧的预算。已测得的 170 KB 突发不是 IDR 帧，所以这是另一项
尚未测量的开销。各恢复路径已经会主动请求关键帧；延长间隔会暴露目前依赖周期性 IDR 的路径。

### H.264 档次

采集、SDP（`internal/app/mediaedge/engine.go` 中的 `H264ProfileLevelID`）、接收和转发校验
原先都要求 Constrained Baseline；浏览器发送端保持 Chrome 的编码顺序，通常协商为 Baseline。
[档次对比](./native-client-media.md#profile-and-parameter-comparison)在 NVIDIA 上测得：
同码率下 Main/High 的 PSNR 比 Baseline 高 0.7–1.1 dB。

私有分支现在用一个共同的范围同时接受 Main 和 High（`encoded.H264ProfileLevel`，
Windows 采集程序和浏览器的 App 观看预检使用同样的范围）。Windows 请求 High 且不用 B 帧；
若 MFT 不接受 High，则保留 Constrained Baseline。现有的实时时间戳检查会拒绝任何重排序输出。
原生发送源声明 `640034`，原生接收端注册 High 和 Constrained Baseline。由于两者都可转发，
接收端重新协商时会显式比较已协商的档次。浏览器发送端按 High、Main、Baseline 系列排序。
Linux 和 macOS 编码器仍输出 Constrained Baseline，在 High 声明下可以正常解码。
Safari 风格的 Constrained High（`640c`）报价与原生接收端仍会协商为 Constrained Baseline，
因为 Pion 按字面匹配档次。目标机器上的画面提升尚未测量。

### 浏览器采集管道

屏幕采集的每一帧都经过 `MediaStreamTrackProcessor` → JavaScript 流 →
`MediaStreamTrackGenerator`，运行在页面线程上，且 `maxBufferSize: 1`
（`src/client/media/sender-video-track.ts`）。在 60 fps 下，渲染、统计轮询或垃圾回收等页面工作
都可能导致丢帧。这与已有的"低运动帧率"TODO 相符，但尚未复现。改在 Worker 中运行同一管道
不会改变它隔离帧的用途。

### 编码格式

浏览器编码偏好（`src/client/webrtc/video-codec.ts`）、SFU 发布枚举和原生接收端都只接受
H.264 和 VP8。AV1 需要沿用现有的实际发送端探测，避免没有硬件编码时用软件 AV1 通过 1080p60
检查，还需要为 App 观看者和转发制定明确策略。只做浏览器到浏览器的 P2P 子集，比原生 AV1
编码的工作量小；后者还需要 Media Foundation AV1 编码器、Go 打包和转发解码。

### 色度采样

所有视频路径都是 4:2:0。Windows 原生采集把 WGC 的 BGRA 画面缩放后转成 NV12（BT.601 有限范围），
两步在同一次 D3D11 视频处理器调用中完成（`native/capture/windows/main.cpp` 中的 `FrameConverter`，
以及 `capture_color.h`）。H.264 MFT、VP8 采集程序和转发用的 H.264 解码器（`h264_decoder.h`）
之间传递的都是 NV12。浏览器采集的格式由浏览器编码器决定，同样是 4:2:0。色度在水平和垂直方向
都减半，会让细小的彩色文字和线条发虚，静止画面中最明显。它不会降低帧率，也不是运动发糊的原因；
后两者取决于码率和自适应。

2026-12-01 的探测（RTX 3080，驱动 621.14，Windows 11 26300）结果：

- 唯一的硬件 H.264 MFT 是 NVIDIA 的。它注册的输入为 NV12、一种平面 4:2:0 格式和一种 RGB 格式。
  它接受 High（`MF_MT_MPEG2_PROFILE` 100），拒绝 High 4:4:4 Predictive（244），
  错误为 `MF_E_INVALIDMEDIATYPE`。这台机器上无法通过 Media Foundation 编码 4:4:4。
- Chrome 和 Edge 158 的接收端支持 H.264 `f4001f`（High 4:4:4 Predictive）、VP9 profile 1
  和 AV1 profile 1，但发送端都不支持。因此浏览器采集无法发送 4:4:4；浏览器观看者可以接收原生发送端
  发来的 4:4:4。
- Media Capabilities 报告可以流畅解码。但 NVDEC 只支持 4:2:0 的 H.264，实际应是软件解码，
  需要实测 1080p60 的解码耗时。

| 路线 | 编码器 | 评估 |
| --- | --- | --- |
| Windows 原生 H.264 High 4:4:4 | 直接调用驱动中的 NVENC 接口（`nvEncodeAPI64.dll`），不经过 Media Foundation | 最直接。NVIDIA 公布这一代 GPU 支持 H.264 4:4:4 编码，本机尚未验证 |
| VP9 profile 1 | libvpx 软件编码 | 1080p60 4:4:4 受 CPU 限制；采集、SFU 发布和转发都要支持 VP9 |
| AV1 profile 1 | 只能软件编码，RTX 3080 没有 AV1 编码器 | 1080p60 无法实时 |
| HEVC 4:4:4 | — | 浏览器只接收 H.265 profile 1 和 2 |

NVENC 路线需要：

- 在现有编码器接口下新增第二个 Windows 编码后端；
- 转换器为该编码器输出 BGRA；
- 明确修改[媒体质量](../standards/media-quality.md)中的 H.264 范围（目前排除 4:4:4）；
- 在 SDP、接收和校验中登记 `f4`；
- 为转发制定策略：转发用的 Media Foundation 解码器只输出 NV12，所以除非转发换用其他解码器，
  4:4:4 只能用于一对一的单路、不解码直接转发的场景（不经过 App 转发，不派生半尺寸画面，
  不使用浏览器辅助分发）；
- 按能力开放的启动选项；
- NVENC 头文件的许可证处理。

同等画质下 4:4:4 需要更多码率，而运动画面主要受码率限制，所以它应作为"文字清晰度"选项，而不是默认值。

实现之前先做验证：

1. 查询 NVENC 的 4:4:4 支持，并把采集画面编码成文件。
2. 用 Pion 通过本机回环发给 Chrome。
3. 在相同码率下比较解码耗时和彩色文字细节。

## 分层诊断

画面从分享者流向观看者，反馈反向流回。比较各层在同一时间窗口的数据，找出第一个低于目标的层：

| 观察到的现象 | 要检查的环节 |
| --- | --- |
| 采集帧率本身就低 | 源内容、WGC 或浏览器采集、GPU 负载 |
| 采集高，编码帧率低或编码耗时高 | 缩放、GPU 回读、CPU、编码器实现 |
| 画面变糊之前带宽估计和目标码率先下降 | RTT、丢包、发送队列、分配 |
| 目标码率已恢复，但编码大小或码率没有恢复 | 编码器自适应的恢复 |
| 尺寸和帧率都正常，运动仍然发糊 | 有效码率与内容复杂度 |
| 分享端输出正常，观看端解码更差 | 发送队列、UDP 路径、抖动缓冲、解码耗时 |

## 复现方法

分享前开启诊断：App 模式选择中的 **诊断启动**，观看页面的 **帮助 → 诊断**。路由使用
**隐私模式**（仅 P2P）。每次播放同一段素材：30 秒静止、60 秒快速运动、30 秒静止。
每次运行后导出分享端和观看端的 **网页报告**，以及 App ZIP（`D`）；浏览器历史约限 8 MiB。

每次只改一个变量：

| 编号 | 采集 | 编码 | 输出 / 编码偏好 | 码率 | 降级偏好 |
| --- | --- | --- | --- | --- | --- |
| N1 | App | H264 | 多人分层，实时优先 | 20 Mbps 预设 | 均衡 |
| N2 | App | H264 | 一对一画质，实时优先 | 20 Mbps | 均衡 |
| N3 | App | H264 | 一对一画质，实时优先 | 20 Mbps | 清晰 |
| N4 | App | H264 | 一对一画质，画质优先 | 20 Mbps | 清晰 |
| B1 | 浏览器 | 自动 | — | 20 Mbps | 均衡 |
| B2 | 浏览器 | H264 | — | 20 Mbps | 清晰 |

浏览器采集的运行要关闭 **自动优化拓扑**，以免 H.264 交给 App 分发。远端观看者的码率取
`min(20 Mbps, 0.6 × 实测上行)`。

汇总一次运行的导出文件：

```powershell
node scripts/debug-layer-summary.mjs --timeline N2-host.json N2-viewer.json N2-app.zip
```

脚本按每 2 秒一个采样输出以下数据：原生编码器的输入/编码帧率、大小、目标与实际码率、QP、
受限原因和自适应次数，以及按原因分开的 WebRTC 丢帧数（`dropRate` 是编码输出超过目标码率时
丢帧器丢掉的帧）；原生传输的目标码率、排队包数与发送队列丢包；浏览器的源/编码/发送帧率、码率、
带宽估计、QP 和受限原因；观看端的接收/解码帧率、抖动缓冲、卡顿和丢包。然后统计每个窗口中
第一个低于 `--threshold`（默认 50）的层。缺失的计数保持为未知。脚本已用按当前导出字段构造的
合成报告检查过，尚未用真实导出验证。
