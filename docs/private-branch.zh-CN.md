# 私有分支说明

本分支 `my-piik-v2.5.3` 基于上游 v2.5.3（`f2f9d27db66565f9234c16d46ddd10f4d143cc16`），
只在本地开发和提交，不推送、不发布。本页用中文概括私有定制，并列出由 agent 编写或修改的文档。
各项细节以链接的负责文档为准；修改私有行为时，同步更新负责文档和本页。

## 定制内容

### 不检查更新，不探测官网

Server 和 App 不再检查上游版本、不显示更新提示，也不自动探测项目官网能否访问。
Server 的 `--check-release` / `--api-url` 参数已删除。帮助和下载链接只在用户主动点击时打开。
详见[配置](./standards/configuration.md#piik-app-configuration)。

### 公网邀请的 STUN 配置

App 的公网邀请默认使用 Cloudflare、小米和哔哩哔哩的 STUN 服务。启动 App 前可用 `PIIK_STUN_URLS`
替换整组地址（最多 6 个 `stun:` 地址）。连接已授权站点时使用站点自己的 `STUN_URLS`。
公网邀请仍使用随包附带的 Cloudflare Tunnel；不想经过外部隧道时，使用自己配置的站点。
详见[配置](./standards/configuration.md#piik-app-configuration)和
[App 说明](../cmd/piik-app/README.zh-CN.md)。

### Windows 原生 P2P 出口网卡

Windows App 的启动页可以为新建的原生 P2P 连接选择一张网卡。默认跟随系统路由。
遇到 Clash TUN 开启时外网观众无法观看原生分享，可在 App 里选择实际联网的网卡后重新分享。
操作步骤见[网络排查](./guide/network.zh-CN.md#windows-app-与-clash-tun)，
设置范围见[配置](./standards/configuration.md#native-p2p-interface-on-windows)。
本机对照和外网复测方法见[调查记录](./research/clash-tun-native-p2p.zh-CN.md)。

### 打包与更新

**打包**：在 `my-piik-v2.5.3` 的同一个干净提交上，同时构建 Linux amd64 Server Docker 镜像和
Windows amd64 App。用 PowerShell 7 运行部署目录中的入口 `Build-Piik.ps1`，它调用仓库内的
`scripts/package-private-release.ps1`。需要准备：仓库锁定版本的 Node、npm、Go，Windows C++
构建工具，以及正在运行的 Linux Docker 引擎（现有本地 QEMU/Debian Docker 即可）。

每次构建在 `releases` 下生成一个"版本-时间"目录，内含 Server 的 `.tar`、`.tar.sha256` 和来源记录，
以及 `windows-app` 目录中的 App ZIP、校验文件和描述文件。两端都通过检查后，才把本地 `release`
分支指向该提交；失败时保留已完成的产物供排查，`release` 不变。

App ZIP 验证通过后会自动解压到同一次构建的 `windows-app/piik-app-windows-amd64`，
并更新 `D:\Code\PIIK-project\Piik App.lnk`，以后直接从该入口启动最新程序。
快捷方式路径加入工作区 `.gitignore`。

**更新**：用该提交的 Server 镜像更新私有 Compose 部署。本机 App 的更新步骤：停止分享，退出旧进程，
把完整的新 ZIP 解压到单独目录，运行与 `runtime` 目录同级的 `piik-app.exe`。顺序是先更新 Server，
再更新 App 和浏览器页面。详见[部署](./deployment.md#private-windows-packaging)和
[App 升级步骤](../cmd/piik-app/README.zh-CN.md#升级)。

### 一对一画质

- 1080p30 码率上限 12 Mbps，1080p60 为 20 Mbps，码率滑块范围 2–50 Mbps。
- App 原生采集新增 **画面输出 → 一对一画质**：只编码原始尺寸一路，带宽不足时降码率而不是切到半尺寸画面。
- Windows 原生 H.264 使用 High 档次（不用 B 帧），浏览器发送端优先 High。
- 原生采集的 **编码偏好**（实时优先 / 画质优先）与 **降级偏好**（清晰 / 均衡 / 流畅）相互独立。

详见[媒体质量](./standards/media-quality.md)、[一对一画质研究](./research/one-to-one-quality.zh-CN.md)
和 [TODO](./todo.md)。

## 文档清单

| 文档 | 负责内容 | 语言 | 私有改动 |
| --- | --- | --- | --- |
| [AGENTS.md](../AGENTS.md) | 协作约束 | 英文 | 新增"私有定制工作流"：分支、禁止推送、打包/更新、不检查更新、私有 STUN |
| [部署](./deployment.md) | 构建身份与私有打包 | 英文；中文见本页"打包与更新" | 删除更新检查，新增 Windows 私有打包 |
| [配置](./standards/configuration.md) | App 配置与网络行为 | 英文；中文见本页相关章节 | 私有 STUN、不检查更新、日志、原生 P2P 出口网卡 |
| [版本](./standards/versioning.md) | 版本身份 | 英文 | 删除上游更新检查规则，指向配置和部署 |
| [工程](./standards/engineering.md) | 模块与接口索引 | 英文 | 删除官网可达性检查 |
| [媒体质量](./standards/media-quality.md) | 画质行为 | 英文；中文见本页"一对一画质" | 码率上限、一对一画质、H.264 档次、编码偏好 |
| [一对一画质研究](./research/one-to-one-quality.md) | 结论与复现方法 | 英文，[中文版](./research/one-to-one-quality.zh-CN.md) | 新增 |
| [TODO](./todo.md) | 未完成事项 | 英文 | Windows 原生 P2P 外网验收、一对一画质验收及后续项 |
| [App 说明](../cmd/piik-app/README.md) | App 使用 | 中英双语，[中文版](../cmd/piik-app/README.zh-CN.md) | 不检查更新、私有 STUN、原生 P2P 网卡入口 |
| [网络排查](./guide/network.zh-CN.md#windows-app-与-clash-tun) | 保持 Clash TUN 开启时使用 Windows App 原生 P2P | 中英双语，[英文版](./guide/network.md#windows-app-and-clash-tun) | 选择网卡、重新连接与收集报告 |
| [已解决问题汇总](./resolved-issues.zh-CN.md) | 已解决问题（汇报用） | 中文 | 新增 |
| [TUN 模式连接问题](./tun-mode-issues.zh-CN.md) | 本机 Clash TUN 下的历史排查 | 中文 | 失败日志、环境和假设 |
| [原生 P2P 调查](./research/clash-tun-native-p2p.zh-CN.md) | 两端日志复核、实测与验收方法 | 中文 | 新增 |
| 本页 | 私有分支中文概览 | 中文 | 新增 |

部署目录中的 `AGENTS.md` 在仓库之外，记录部署目录用途和 **打包**/**更新** 指令，
与本页"打包与更新"一致。
