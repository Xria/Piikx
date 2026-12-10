<p align="center"><img src="./docs/assets/brand-mark.svg" width="64" height="64" alt="Piik 吉祥物"></p>
<h1 align="center">Piikx</h1>
<p align="center"><strong>来，看点<br>好康的。</strong><br>私密屏幕共享，邀请最多 20 位朋友观看。</p>
<p align="center">
  <a href="https://github.com/Xria/Piikx/releases">下载</a> ·
  <a href="./docs/guide/README.zh-CN.md">使用指南</a> ·
  <a href="https://github.com/TNTcraftHIM/Piik">上游 Piik</a> ·
  <a href="https://demo.piik.tv">上游在线版</a>
</p>
<p align="center">
  <a href="./LICENSE"><img src="https://img.shields.io/badge/license-MIT-36564f?style=flat-square" alt="MIT 许可"></a>
  <img src="https://img.shields.io/badge/viewers-up_to_20-36564f?style=flat-square" alt="最多 20 位观众">
  <img src="https://img.shields.io/badge/media-P2P_first-36564f?style=flat-square" alt="优先使用 P2P 连接">
</p>
<p align="center"><a href="./README.md">English</a> · 简体中文</p>

Piikx 是免费开源的私密屏幕共享工具 [Piik](https://github.com/TNTcraftHIM/Piik) 的定制版，适合游戏直播、一起看电影、展示绘画或分享照片。
选择画面，把邀请链接发给朋友，对方用浏览器即可观看。Piikx 跟随上游版本更新，界面和用法与 Piik 相同，
另外加入了声网转发、一对一画质、AV1 编码和房主总上行上限等功能，见 [Piikx 新增功能](#piikx-新增功能)。

<details open>
<summary>客厅小剧场 · 展开 / 收起动画</summary>

<p align="center"><img src="./site/assets/living-room.svg" width="720" height="472" alt="戴着小金冠的房主换上手柄、画笔、相机和遥控器，朋友们坐在沙发上一起看游戏、画作、照片和电影。"></p>

</details>

[功能](#功能) · [Piikx 新增功能](#piikx-新增功能) · [开始使用](#开始使用) · [自行部署](#自行部署) · [参与贡献](#参与贡献)

## 功能

- **观看无须安装。** 朋友通过邀请链接，用电脑或手机浏览器加入。
- **用 Piik App 或已有 Piik 站点分享。** 支持屏幕、窗口、浏览器标签页和摄像头；可选来源与音频能力取决于平台。
- **优先直接连接。** 画面优先在设备之间传输（P2P）。直连不通时，自建站点可以用自带的媒体转发（SFU）或声网转发兜底。
- **房间由你管理。** 支持邀请链接、房间号和可选的房间密码，一位房主、最多 20 位观众。
- **边看边聊。** 加入房间语音，发送文字和表情，也可开启弹幕。
- **让朋友接手操作。** 通过 Piik App 分享窗口或屏幕并授权远控，也可允许多人共用键鼠或使用受支持的手柄一起玩，随时结束控制。[查看设置方法](./docs/guide/remote-control.zh-CN.md)。
- **灵活的观看方式。** 支持深浅主题、播放控制、画中画和连接拓扑查看。
- **一个程序就能建站。** 网页、房间管理和可选的媒体转发打包在同一服务端程序中。

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="./docs/assets/room-zh-dark.png">
    <img src="./docs/assets/room-zh-light.png" width="860" alt="Piik 房间：共享的游戏画面、播放控件、聊天入口和坐在沙发上的朋友，房主戴着小金冠。">
  </picture><br>
  <sub>界面预览 · 示例房间与生成的游戏画面</sub>
</p>

## Piikx 新增功能

- **声网转发。** 站点配置声网后，房主可以在 **分享设置 → 连接设置 → 转发方式** 选择 **声网省额度** 或 **声网低延迟**，
  让 P2P 连不通的观众经声网观看；开启 **强制走转发** 则直接走转发。分享设置会显示本月额度和本次开播用量，
  额度用完后本次分享改走 P2P。[转发设置](./docs/guide/sharing.zh-CN.md#转发与隐私模式)
- **一对一画质。** 用 Windows App 分享窗口或屏幕时，可以在选源窗口把 **画面输出** 设为 **一对一画质**：
  只编码原始尺寸，带宽不够时降低码率而不缩小画面。1080p30 与 1080p60 的码率上限提高到 12 与 20 Mbps，
  码率滑块范围为 2–50 Mbps。[一对一画质](./docs/guide/sharing.zh-CN.md#一对一画质)
- **AV1 编码。** **视频编码** 新增 **AV1**：浏览器采集只对能解码 AV1 的直连观众使用；
  App 采集在有显卡 AV1 编码器、站点转发也支持 AV1 时只发 AV1。[AV1 的适用范围](./docs/guide/sharing.zh-CN.md#av1)
- **房主总上行上限。** 多人观看时，在 **分享设置 → 画面 → 画面细调 → 总上行上限** 限制本机发出的画面总带宽，
  按当前观看路数均分。[总上行上限](./docs/guide/sharing.zh-CN.md#总上行上限)
- **编码与降级偏好。** App 采集可以选 **实时优先** 或 **画质优先** 编码；带宽不足时按 **清晰**、**均衡** 或
  **流畅** 取舍。Windows 原生采集和浏览器发送端优先使用 H.264 High。
- **版本号与刷新提示。** 网页帮助菜单和 App 页面显示版本号，例如 `v2.9.0.161`。站点更新后，
  已打开的网页顶栏会提示 **有新版本**，点 **刷新页面** 即可。Server 和 App 不检查上游更新，也不访问上游官网。
- **Windows 原生 P2P 出口网卡。** 开着 Clash TUN 等虚拟网卡时，可以在 App 启动页指定实际联网的网卡。
  [设置方法](./docs/guide/network.zh-CN.md#windows-app-与-clash-tun)
- **诊断上传。** 开启 **帮助 → 诊断** 后，房主和观众的网页诊断每 5 分钟发送到站点，也可以点 **上传诊断** 立即发送；
  房主还能一键收集所有观众的报告。[反馈问题](./docs/guide/troubleshooting.zh-CN.md#反馈问题)
- **角色颜色。** 点自己昵称旁的色点，给沙发上的小人换个颜色。

## 开始使用

**收到邀请？** 在电脑或手机浏览器打开朋友发来的完整链接即可观看。画面没有自动播放时，点 **播放**。

1. **选择分享方式。** 电脑上用浏览器分享屏幕、窗口或标签页时，打开你们使用的 Piik 站点；
   没有站点时，可以先用上游的[在线版](https://demo.piik.tv)（不含 Piikx 新增功能）。手机浏览器支持摄像头时，也能分享摄像头画面。
   要用 Piik App 分享，从 [Piikx Releases](https://github.com/Xria/Piikx/releases) 下载 `piik-app-windows-amd64.zip`，
   完整解压后打开 `piik-app.exe`。邀请异地朋友时，选 **公网邀请**，再点 **进入 Piik**。
2. 点 **开始分享**，选要给朋友看的画面。如果选源窗口提供声音选项，需要分享声音时将它打开。
3. 看到预览后，在 **准入方式** 下点 **复制**，把完整链接发给朋友。分享期间保持这个标签页打开；使用 App 时也要保持 App 运行。

<p align="center"><img src="./docs/assets/quickstart.svg" width="640" alt="选择画面，发送邀请，一起观看。"></p>

打开 **互动 → 语音** 即可一起聊天，开播前后都能使用。
房主开启语音后，大家自行加入收听，想说话时再打开自己的麦克风。

Piik 默认跟随系统语言，中文系统显示简体中文，其他语言显示英文。
顶部的 **中 / EN / ✦** 可切换中英文或体验纯视觉模式。
Piik App 可创建本地房间或临时公网邀请，也能在后台为已授权站点提供采集能力。分享期间需保持 App 运行。

[**图文上手教程 →**](./docs/guide/getting-started.zh-CN.md) · [**问题排查 →**](./docs/guide/troubleshooting.zh-CN.md)

Piikx 目前只发布 Windows x64 App。macOS、Linux 和安卓可以使用[上游 Piik 的程序包](https://github.com/TNTcraftHIM/Piik/releases)，
但不含 Piikx 新增功能。

浏览器采集需要 HTTPS 或 `localhost`。Piik App 的公网邀请和上游在线版使用 P2P，
参与者之间需要可用的 UDP 通路。校园网、画面连接失败或虚拟局域网的用法，见[网络排查与连接方案](./docs/guide/network.zh-CN.md)。

## 自行部署

部署 Piik Server，为朋友搭建自己的站点。Piikx 的 Server 以 Linux x64 Docker 镜像发布。

<p><a href="./docs/operations/self-hosting.zh-CN.md#使用-docker-compose"><img src="https://img.shields.io/badge/Deploy_with-Docker_Compose-2764c4?style=for-the-badge&amp;logo=docker&amp;logoColor=white" alt="使用 Docker Compose 部署 Piik"></a></p>

从 [Piikx Releases](https://github.com/Xria/Piikx/releases) 下载 `piik-custom-<构建号>-amd64.tar` 和同名的
`.sha256` 文件，核对校验值后导入镜像：

```sh
docker load -i piik-custom-<构建号>-amd64.tar
```

导入后得到镜像 `piik-local:custom-<构建号>`。按 [Docker Compose 部署](./docs/operations/self-hosting.zh-CN.md#使用-docker-compose)
准备 `compose.yaml` 和 `.env`，把 `.env` 里的 `PIIK_IMAGE` 设为这个镜像名，再启动。
其他平台可以[从源码运行](./docs/README.md#run-from-source)。对外提供服务时，再配置域名、HTTPS 反向代理和 STUN 地址。
房间数据保存在 SQLite 中。

**启用声网转发：** 在声网控制台创建使用「App ID + Token」安全模式的项目，把 App ID 和主要证书写入部署环境文件的
`AGORA_APP_ID` 与 `AGORA_APP_CERTIFICATE`。声网转发需要同时启用媒体转发（设置 `SFU_UDP_PORT`，不开 `SFU_ONLY`），
月度额度等选项见[声网转发配置](./docs/standards/configuration.md#agora-picture-relay)。

[**部署自己的站点 →**](./docs/operations/self-hosting.zh-CN.md) · [配置参考](./docs/standards/configuration.md) · [从源码运行](./docs/README.md#run-from-source)

## 参与贡献

Piikx 的问题请在 [Piikx Issues](https://github.com/Xria/Piikx/issues) 反馈。上游 Piik 也有的问题、翻译和通用改进，
欢迎直接贡献给[上游项目](https://github.com/TNTcraftHIM/Piik)，见[社区参与方式](./CONTRIBUTING.md#ways-to-help)和
[翻译教程](./docs/guide/translating.zh-CN.md)。[项目目录说明](./docs/standards/engineering.md#repository-layout)介绍了代码结构。

## 许可

Piik 自有代码采用 [MIT 许可](./LICENSE)，依赖保留各自的[许可与声明](./licenses/README.md)。
声网转发使用第三方商业 SDK，遵循声网的服务条款。

## 与上游的关系

Piikx 基于 [TNTcraftHIM/Piik](https://github.com/TNTcraftHIM/Piik)，并随上游版本合并更新。
版本号在上游版本后加第四段构建数，例如 `v2.9.0.161`，数字越大越新。
上游的[官网](https://piik.tv/?lang=zh-CN)、[文档中心](https://piik.tv/docs/zh/)和[在线版](https://demo.piik.tv)介绍并运行的是上游 Piik，不含 Piikx 新增功能。
