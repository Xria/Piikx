# 开着 Clash TUN 使用 Piik 原生 P2P

2026-12-01。针对 Windows 原生 Host 向外网浏览器分享，建议让用户为 Piik 的原生 P2P 选择出口网卡。
在这台电脑上选择「以太网」，由每条对端连接的 UDP socket 绑定该网卡当前的 IPv4 地址和临时端口。
实测已确认这能改变 STUN 看到的映射。Windows App 启动页现已提供单网卡选项，原生 App 到原外网观看者的成功率仍待对照。
此前各轮环境和操作见[原排查记录](../tun-mode-issues.zh-CN.md)。

## 两端日志能确定什么

核对了 `test` 根目录和 `test/local` 下的 22 份浏览器报告，按内容去重后为 20 份。
原生端核对了发布提交 `13c167e3039a` 的三个诊断 ZIP 以及目录中的 `client.log`、`client.log.1`。
ZIP 保留了后来已被轮转的建连记录。以下次数按连接统计，剔除本机预览和文件间重叠的记录。时间为 UTC+8。

| 对照 | 日志中的结果 |
| --- | --- |
| 原生 Host，11 月 29 日 23:24 至 30 日 00:01 | 17 条远端连接进入 ICE 检查，1 条成功。成功的那条使用普通公网 UDP 候选，在 23:27:35 完成 DTLS，一直保持到 23:59:35。 |
| 重新开播后的 4 条失败连接 | 观看端最后一次采样分别累计发出 208、205、206、208 次 ICE 检查。每条收到的对端请求和响应都为 0。 |
| 同期浏览器发送给同一观看者 | Google Chrome 158 的 6 条均连上，Host 的 ICE 从 `checking` 到 `connected` 耗时 427–544 毫秒。4 条留有选中候选对的详细统计，均为 `networkType: ethernet`，公网端口与以太网本地端口一致。另 2 条只有建连状态。 |
| 原生端的 STUN 和首次发送 | 上述 17 轮每轮均记录 6 次成功的 STUN 观测，同一轮返回同一公网地址和端口。每轮的 UDP mux 也登记了观看者的公网 IP。Pion 在首次向目标写入时先登记、再调用底层发送，日志只能证明已尝试写入。[Pion 源码](https://github.com/pion/ice/blob/v4.4.8/udp_muxed_conn.go) |

因此能定位到原生路径的 ICE 建连阶段。成功和失败两类原生连接都出现过公网端口与本地端口不同。
这个差值能帮助辨认路径，单凭差值无法推断丢包位置。统计也不能确定是 TUN 转发、上游网络还是返回路径丢了某一个包。
此外，`punch-prepared: false` 描述的是两端 App 才能参与的可选准备。纯浏览器观看端随后仍正常尝试普通 ICE。

## 本机重复对照

保持 TUN、自动路由及 Site 配置开启，交替新建两类 IPv4 UDP socket，各做三轮。
每个 socket 都顺序请求自建 Site 的 UDP 3478、3479、3480，核对响应来源、STUN 事务及返回的映射端口。

| socket 绑定 | 三轮结果 |
| --- | --- |
| 通配地址，出口交由 Windows 选择 | 每轮的三个 Site 端口都能应答，观测到的公网端口每轮都比本地大 1。 |
| 以太网 IPv4，端口由系统分配 | 每轮的三个 Site 端口都能应答，观测到的公网端口每轮都等于本地。 |

三次目的端口位于同一个 Site IP。这是对本机出口的验证。端到端的对照来自上面的浏览器记录。

## Windows App 的单网卡实现

1. **把出口选择限定在原生 P2P。** 默认跟随系统路由。在 Windows 启动页选中以太网后，App 在打开对端 socket 时解析该接口当前的 IPv4 地址并绑定。网卡离线时，启动页会显示该状态，用户可选其他网卡或切回系统路由。现有 `--lan-address` 管 Local 邀请和 HTTPS 监听。明确选择 IPv4 后，该原生对端连接只提供 IPv4 路径。[现有配置](../standards/configuration.md)
2. **保留每条连接自己的 socket。** 从普通 P2P 建连及打洞准备的建 socket 入口应用同一选择。STUN、ICE 检查及媒体复用实际的 socket。若预打洞成功，交给 ICE 的就是胜出的那一个。发送、原生接收及转发的对端连接共用这项策略。本机预览、播放和 SFU 发布也会使用媒体引擎，应按连接用途区分。观察到的公网候选要来自所选出口，若启用可选网关映射，也要核对映射指向该接口的本地地址和端口。[原生 socket](../../internal/app/mediaedge/ice_socket.go) · [对端连接](../../internal/app/mediaedge/edge.go) · [接收](../../internal/app/mediaedge/receiver.go) · [打洞准备](../../internal/app/mediaedge/punch.go) · [网关映射](../../internal/app/portmapping/mapping.go)
3. **先验证选定单网卡。** 当前 Pion 会基于通配 socket 枚举多个本机候选，过滤 Meta 候选仍会留下同一个通配 socket。绑定具体地址可沿用 Piik 的单 socket 设计。若以后需要同时尝试以太网、Wi-Fi 和 VPN，再评估每接口独立收集并通过 `MultiUDPMux` 汇总，各自的 STUN 结果和可选网关映射须对应各自的 socket。[Pion 通配绑定](https://github.com/pion/ice/blob/v4.4.8/udp_mux.go) · [Pion 多接口实现](https://github.com/pion/ice/blob/v4.4.8/udp_mux_multi.go)

在同一台开启 TUN 的 Windows 主机上，原生媒体引擎读取启动页保存的「以太网」选择，交替重复了上面的三轮 Site 探测，得到相同的端口结果。打洞准备开始后再切换设置，本轮仍保留了原 socket 和观测到的端口。本机 WebRTC 接收端也收到了经选定以太网 IPv4 建连的加密视频。原外网观看者的首次连接成功率仍待复测。

如果暂时使用旧版，纯浏览器分享可以直接尝试这次已观察到的浏览器发送路径。
若必须保留原生采集，也可对固定观看者做配置对照。在 Clash 的 `tun.route-exclude-address` 中同时排除
自建 Site 的实际 STUN IPv4 和观看者本次的公网 IPv4，各用一条 `/32`。这样至少有一个 STUN 候选与对端检查走同一个物理出口。
用 Windows 路由查询确认到两个目的地均选中以太网，再新建连接。仅加 `PROCESS-NAME,piik-app.exe,DIRECT` 仍由内核接收并代发。
地址排除作用于整机访问这两个 IP 的流量，观看者换公网 IP 需要更新。这里尚未用真实观看者验证这组排除规则。[mihomo TUN 配置](https://wiki.metacubex.one/config/inbound/tun/#route-exclude-address) · [Windows 路由实现](https://github.com/MetaCubeX/sing-tun/blob/v0.4.28/tun_windows.go)

验收时保留同一 Site、原生采集、仅 P2P 房间和同一外网观看者，TUN 全程开启。交替用系统路由和指定以太网，
每种设置做 10 次独立建连，记录首次尝试成功数、到首帧耗时、选中 UDP 候选对及是否收到双向 ICE 检查，
同时核对本机预览和停播后重开。若指定网卡后仍然只有 STUN 成功，在一轮失败时同步查看以太网、Meta
和观看端的 ICE 检查，按同一事务核对请求和响应，确定最先消失的环节。
