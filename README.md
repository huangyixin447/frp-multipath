# FRP Multipath

FRP Multipath 是基于 frp 的 TCP/UDP 多中继转发工具，最初为改善 Windows 远程桌面（RDP）的体验而开发。它在多条线路上重复发送数据，以额外带宽换取较少的交互卡顿。Windows 端和中继可下载上游发行包。 [上游发行版](https://github.com/ozil56/frp-multipath/releases/latest)

## macOS 客户端

同一个 Mac 访问端 `frpc-access` 可以连接 Windows 远程桌面，也可以连接 Mac 原生高性能屏幕共享。两个目标可以写在同一份 `frpc-access.toml` 里，用 `connect -target` 选择。两种连接共用 FRP Multipath 中继。

| 从 Mac 访问 | 被控端程序与配置 | Mac 上打开的应用 |
|---|---|---|
| Windows | 上游 v2.4.5 的 `frpc.exe` 与 `frpc.toml` | Microsoft Windows App |
| Mac | 本仓库构建的 `frpc` 与 `frpc.toml`，目标配置 `mode = "mac-screen"` | macOS 原生「屏幕共享」 |

[下载 Apple Silicon ZIP（v2.4.5-macos.2）](https://github.com/huangyixin447/frp-multipath/releases/download/v2.4.5-macos.2/FRP-Multipath-v2.4.5-macos.2-darwin-arm64.zip) · [发布说明](https://github.com/huangyixin447/frp-multipath/releases/tag/v2.4.5-macos.2) · [SHA-256 校验文件](https://github.com/huangyixin447/frp-multipath/releases/download/v2.4.5-macos.2/SHA256SUMS.txt)

解压即可使用，运行时无需 Go。该包使用临时签名，未做 Apple Developer ID 签名或公证，首次运行可能需要在 macOS 中手动允许。 [Apple 的打开说明](https://support.apple.com/zh-cn/102445) · [从源码构建](BUILD-MULTIPATH.txt)

### Mac 访问 Windows

Windows 被控端发布本机的 RDP 端口，通常为 `3389`。把中继地址、目标名和该目标的 FRP 密钥填进 Mac 的 `frpc-access.toml`，将 `localPort` 设为 Mac 上的空闲端口，例如 `16388`。在 Mac 访问端程序目录执行以下命令，把 `desktop` 换成实际目标名。

```sh
chmod 600 ./frpc-access.toml
./frpc-access check -c ./frpc-access.toml &&
./frpc-access connect -c ./frpc-access.toml -target desktop
```

`connect` 启动或复用当前 macOS 登录会话中的后台转发，再打开 Windows App。关闭终端后可继续使用。运行 `./frpc-access status -c ./frpc-access.toml` 查看各条分支，运行 `./frpc-access stop -c ./frpc-access.toml` 停止转发。用同一份配置切换目标前，先停止当前转发。

想免去重复输入 Windows 密码，可在 Windows App 的「设备」中添加一台电脑，地址填写访问端的本机入口，例如 `127.0.0.1:16388`，然后为该设备选择保存的凭据。后台转发运行期间，双击这张设备卡片即可使用保存的 Windows 账号。 [Mac 访问 Windows 部署步骤](doc/multipath-setup.md#在-macos-使用-windows-app) · [Microsoft 凭据设置](https://learn.microsoft.com/zh-cn/windows-app/user-account-settings-add-remove-manage)

### Mac 访问 Mac

两端都使用运行 macOS Sonoma 14 或更新版本的 Apple Silicon Mac。被控端开启「屏幕共享」，用 `frpc` 发布本机的 `mac-screen` 目标。主控端使用 `frpc-access connect -c ./frpc-access.toml -target mac-mini`，把 `mac-mini` 换成实际目标名。主控端会按需申请 `sudo` 创建临时网络接口，随后以普通用户转发并打开「屏幕共享」，登录时选「高性能」。这条路径目前在终端前台运行，按 Control+C 停止。 [两端配置示例](doc/multipath-setup.md#macos-高性能屏幕共享mac-screen) · [Apple 高性能屏幕共享要求](https://support.apple.com/guide/remote-desktop/apdf8e09f5a9/mac)

Mac 访问 Windows 已用上游 v2.4.5 发布端和两台公网中继实测登录，四条 TCP/TLS 和 QUIC/UDP 分支均有流量。RDP 后台启动、复用和停止已在 macOS 本机验证。Mac 高性能屏幕共享的自动化测试覆盖了双中继转发、单中继断开和空闲后重新连接的 UDP 首包，两台真实 Mac 的原生高性能会话仍待完整验收。

## 为什么做这个项目

起因是用单台腾讯云轻量应用服务器转发 RDP 时，晚高峰会出现画面停顿和键鼠响应变慢。平时即使吞吐量很高，偶发的排队、延迟尖峰和丢包也足以打断一次交互。单路 frp 转发会把这条线路的波动传到桌面。

腾讯云轻量应用服务器 **锐驰型** 标注 200 Mbps 公网峰值带宽。阿里云同类产品是 **轻量应用服务器（SAS）通用型**，官方标注最高 200 Mbps 公网峰值带宽。两家均将峰值描述为上限，高峰期共享资源争抢可能影响实际带宽。项目的卡顿观察来自特定线路，实际表现随地域、运营商和时段变化。腾讯云现行文档将流量穿透列入轻量应用服务器的禁止用途。部署中继时应选允许此用途的产品。[腾讯云实例套餐说明](https://cloud.tencent.com/document/product/1207/44755) · [阿里云实例规格族](https://help.aliyun.com/zh/simple-application-server/product-overview/instance-families/) · [阿里云使用限制](https://help.aliyun.com/zh/simple-application-server/product-overview/limits)

## 怎样用带宽换稳定性

访问端和发布端各运行一个增强版程序，通过多台独立 `frps` 转发。每份业务数据同时发往就绪路径。接收端使用先到的可交付副本，再丢弃重复副本。TCP 字节流仍按顺序交付，UDP 数据报可独立交付。一个慢中继的副本可以迟到，已经从其他线路到达的同一份数据可以继续处理。

每台中继可同时使用 TCP/TLS 和 QUIC/UDP，三台中继最多六条路径。六条路径都在发送时，同一份业务数据可能发出六份，另有传输开销。实际用量取决于同时就绪的路径。线路同时拥塞，或共享同一段已经拥塞的接入链路时，收益会下降。

## 适用场景

- 远程办公、家用或办公室电脑的 RDP 接入，尤其是单路平时可用、忙时偶发卡顿的链路。
- 有两台或更多可自管中继，客户端和目标电脑都能连到它们，愿意用额外流量换取更少的延迟尖峰。
- 其他需要及时响应的 TCP/UDP 服务也可通过本机端口转发。批量备份、大文件传输等以吞吐或流量成本为主的业务，通常更适合单路。

## 开始使用

以下步骤适用于 Windows 访问端。

1. 下载并解压 [v2.4.5](https://github.com/ozil56/frp-multipath/releases/tag/v2.4.5) 的 `FRP-Multipath-2.4.5.zip`。访问端和发布端支持 Windows x64，中继支持 Linux x64 和 Windows x64。
2. 在各中继上运行增强版 `frps`。分别在发布端和访问端的程序旁准备同名 TOML。发布端用 `frpc.exe` 和 `frpc.toml`，访问端用 `frpc-access.exe` 和 `frpc-access.toml`。每个端点只需一份 TOML，依次写入所有中继。
3. 从解压后的目录直接运行两端程序。访问机上的应用连接 TOML 中配置的本机监听地址。示例 RDP 命令为 `mstsc /v:127.0.0.1:16388`。 [部署指南](doc/multipath-setup.md)

## Windows 访问端面板

- **连接设置**可以添加、修改和移除中继。选中一台中继，可填写显示名称及 QUIC / UDP、TCP / TLS 地址。同一个地址同时支持两种协议时，在两个地址框填相同的值。TCP / TLS 地址留空时只走 QUIC / UDP。点击「保存设置」写回当前 TOML。转发目标的名称、本机端口和密钥在 TOML 的 `[[targets]]` 中填写。
- **连接状态**上方列出本机转发目标。点击某个目标，下方只列出该目标的分支，每行显示「中继」「公网传输」和「状态」。一个中继同时启用 TCP 和 UDP 时，会显示两条分支。两条共用设置的名称，名称留空时各自显示 `IP:PORT`。
- **系统托盘**里的「FRP 多中继连接」可重新打开面板。关闭窗口时程序留在托盘。没有本机连接时，访问端显示「待命」，有 TCP 会话或 UDP 数据才连接中继。打开的 TCP 会话即使没有流量也会保持，最后一个会话结束后约 30 秒释放中继连接。

## 多个访问端与远程桌面接管

同一个目标可以同时接受多个访问端。每个访问端独立建立自己的多路转发会话，发布端分别连接实际服务。转发程序只处理 TCP/UDP。两台电脑使用同一 Windows 账号切换到同一远程桌面会话时，由目标 Windows 完成接管并通知原访问端。

在两台 Windows 访问机上开启 RDP 自动重连，经三台中继的六条路径，用同一测试账号按 **A → B → A** 登录同一桌面。三次从启动测试客户端到进入桌面分别用时 **3.28 秒、4.87 秒、2.24 秒**。两次接管中，原访问机都收到 Windows 的「被另一连接替换」通知（原因码 `0x00000005`）。每次观察 15 秒，原访问机均为 0 次自动重连，接管后的访问机持续在线。

## 认证与三端配置

多路认证以**目标名称**为单位。本例使用两台中继发布名为 `desktop` 的桌面。把示例域名替换为自己的中继地址，把示例中的 `REPLACE_DESKTOP_KEY` 替换成**同一个随机密钥**（32 字节随机数，写成 64 个小写十六进制字符）。每个目标使用自己的密钥，同一目标在所有中继上的密钥一致。发布包中的 `init` 可以生成三端的配套配置。

在 frps 的 **Proxies → Multi-Relay** 管理本机目标。在 **Relay connection** 查看 TCP/UDP 端口，并点击 **Copy [[relays]]** 复制中继配置。在任一台点击 **Create credential** 并复制密钥，再分别登录其余中继，用 **Paste existing** 填写同一个目标名和密钥。发布端和访问端也填写这一组目标名和密钥。每台 frps 独立保存。 [Multi-Relay 管理配置](doc/multi-relay-management.md)

### 1. Windows 发布端 `frpc.toml`

把文件放在发行包的 `frpc.exe` 旁。两端程序按文件名推断角色，`version` 和 `role` 可以省略。`localPort` 连接发布机自身的 `127.0.0.1` 端口。若代理另一台局域网设备，改用 `local = "192.168.1.50:3389"`。

```toml
[[relays]]
endpoint = "relay-1.example.net:6500"

[[relays]]
endpoint = "relay-2.example.net:6500"

[[targets]]
name = "desktop"
localPort = 3389
credential = "REPLACE_DESKTOP_KEY"
```

### 2. Windows 访问端 `frpc-access.toml`

把文件放在 `frpc-access.exe` 旁。使用同样的中继地址、目标名称和密钥。`[[relays]]` 中的 `name` 是可选显示名称，`[[targets]]` 中的 `name` 是两端和中继共同使用的目标名称。`localPort = 16388` 在访问机的 `127.0.0.1:16388` 监听。需要访问其他目标时继续添加 `[[targets]]`，为每个目标填写自己的监听端口和密钥。

```toml
[[relays]]
name = "中继 A"
endpoint = "relay-1.example.net:6500"

[[relays]]
endpoint = "relay-2.example.net:6500"

[[targets]]
name = "desktop"
localPort = 16388
credential = "REPLACE_DESKTOP_KEY"
```

同一中继的 TCP 和 UDP 端口一致时使用 `endpoint`，例如 `endpoint = "relay-1.example.net:6500"`。端口分开时用 `udpAddress` 和 `tcpAddress`。只使用 QUIC / UDP 时只写 `udpAddress`。 [完整字段和复制方法](doc/multipath-setup.md#简化-toml)

### 3. 每台增强版 frps 的 `relay.json`

两台中继各保存一份。`listen` 用于 QUIC/UDP，`tcpListen` 用于 TCP/TLS，`pairs` 是中继用来验证两端的目标和密钥。以 `frps -c frps.toml --multipath-config relay.json` 启动。

```json
{
  "listen": "0.0.0.0:6500",
  "tcpListen": "0.0.0.0:6500",
  "pairs": [
    {
      "name": "desktop",
      "credential": "REPLACE_DESKTOP_KEY"
    }
  ]
}
```

### 谁验证谁

1. **两端验证中继。** 发布端和访问端根据目标名称和共享密钥，在内存里建立对中继 TLS 证书的信任。上面的配置无需另行分发 CA 文件。
2. **中继分别验证两端。** 两端向各自连接的 frps 提交目标名、角色和与本次 TLS 连接绑定的认证证明。密钥原文留在配置文件里。每台 frps 按本机的目标密钥核验，验证通过后，为每个 `ingress` 访问会话配对独立的 `backend` 转发连接。
3. **业务服务验证用户。** 隧道建立后，RDP 仍由目标电脑验证 Windows 账号。该目标的共享密钥可用于声明访问或发布角色，应像密码一样保管。

### 与官方 FRP 的 `auth.token` 有什么区别

| 模式 | 密钥的作用范围 | 配置位置和验证方式 |
| --- | --- | --- |
| 官方 FRP 的 `token` 模式 | 一个 `frps` 实例的普通控制登录 | `frps.toml` 配置一个 `auth.token`。连到这台中继普通控制端口的官方 `frpc` 使用相同的 `auth.token`，由 `frps` 验证登录。 |
| FRP Multipath | 一个命名目标在各中继上的访问与发布 | 两端把 `credential` 写在对应的 `[[targets]]` 中。每台 `frps` 在增强端口上按本机配置文件或管理页录入的目标密钥核验两端，并按目标名称配对。 |

同一个增强版 `frps` 可以同时提供这两种入口。普通控制端口继续使用 `frps.toml` 的认证配置，增强端口独立使用 `relay.json`。 [官方 FRP 身份认证文档](https://gofrp.org/zh-cn/docs/features/common/authentication/)

## 源码与许可

改造基于 [fatedier/frp v0.71.1](https://github.com/fatedier/frp/tree/v0.71.1)，沿用 [Apache-2.0](LICENSE)。见 [改动说明](NOTICE)、[构建与测试](BUILD-MULTIPATH.txt) 和 [上游文档](README.upstream.md)。
