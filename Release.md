## FRP Multipath v2.4.5-macos.2

Apple Silicon macOS 统一客户端，含 `frpc-access`（访问端）、`frpc`（Mac 发布端）、两份 TOML 配置模板和依赖许可证。Windows 发布端和中继可沿用上游 v2.4.5。

- **Mac 访问 Windows**：`connect -target windows-desktop` 启动或复用后台转发并打开 Windows App。关闭终端后仍可连接，用 `status` 查看分支，用 `stop` 停止。可在 Windows App 中保存本机入口及 Windows 登录凭据。
- **Mac 访问 Mac**：两端用 `mac-screen` 目标配合原生高性能屏幕共享，TCP 控制流和三组 UDP 媒体端口共用多中继。修复了空闲断开后重连丢 UDP 首包的问题。主控端会按需申请权限创建临时网络接口，转发在前台运行。

解压后按包内的 `README-macos.txt` 填写配置。Apple Silicon Mac 运行二进制无需安装 Go。 [Apple Silicon ZIP](https://github.com/huangyixin447/frp-multipath/releases/download/v2.4.5-macos.2/FRP-Multipath-v2.4.5-macos.2-darwin-arm64.zip) · [配置与启动](https://github.com/huangyixin447/frp-multipath/blob/v2.4.5-macos.2/README.md#macos-客户端)

Mac 访问 Windows 已与上游发布端和两台公网中继实测，四条分支均有流量。macOS 后台启停、复用与空闲重连通过本地测试。高性能屏幕共享已通过双中继模拟、断一路续传和 UDP 首包回归测试，两台真实 Mac 的原生高性能会话仍待完整验收。

包使用临时签名，未做 Apple Developer ID 签名或公证。将校验文件与 ZIP 放在同一目录，执行 `shasum -a 256 -c SHA256SUMS.txt`。 [SHA-256 校验文件](https://github.com/huangyixin447/frp-multipath/releases/download/v2.4.5-macos.2/SHA256SUMS.txt) · [Apple 的打开说明](https://support.apple.com/zh-cn/102445)

## FRP Multipath v2.4.5-macos.1

这是本 fork 的 Apple Silicon macOS 访问端发布包。解压后使用包内的 `frpc-access`，运行时无需安装 Go。Windows 发布端与中继沿用上游 v2.4.5。

1. 在 Mac 安装 Microsoft Windows App。Windows 发布端和中继可以使用上游 v2.4.5，配置方法见部署指南。
2. 下载并解压 Apple Silicon 版。打开终端，进入解压后的目录。
3. 将已有的 Multipath 访问端配置放到该目录，命名为 `frpc-access.toml`。首次配置可以复制 `frpc-access.example.toml`，填写与 Windows 发布端一致的中继地址、目标名和密钥。

```sh
chmod 600 ./frpc-access.toml
./frpc-access check -c ./frpc-access.toml
./frpc-access connect -c ./frpc-access.toml
```

`connect` 会打开 Windows App。用 Windows 账号登录，在终端按 Control+C 停止转发。配置有多个访问目标时，追加 `-target desktop`，并替换为实际目标名。也可以用 `run` 启动转发，再在 Windows App 手动连接配置的本机回环地址，例如 `127.0.0.1:16388`。

实机测试使用 Apple Silicon Mac 上的 Windows App、Windows 上的原版 v2.4.5 `frpc.exe` 和两台公网中继。四条 QUIC/UDP 与 TCP/TLS 分支均有收发，并成功进入 Windows 桌面。该会话使用 RDP TCP，RDP 应用层 UDP 尚未实机验证。

包内附有配置模板、许可文件。程序使用临时签名，未做 Apple Developer ID 签名或公证。macOS 首次运行可能提示无法验证开发者。可以把 `SHA256SUMS.txt` 和未解压的 ZIP 放在同一目录，执行 `shasum -a 256 -c SHA256SUMS.txt` 核对下载内容，再按 Apple 的说明处理系统提示。 [SHA-256 校验文件](https://github.com/huangyixin447/frp-multipath/releases/download/v2.4.5-macos.1/SHA256SUMS.txt) · [Apple 的打开说明](https://support.apple.com/zh-cn/102445)

[完整部署指南](https://github.com/huangyixin447/frp-multipath/blob/v2.4.5-macos.1/doc/multipath-setup.md)

## FRP Multipath 2.4.5

FRP Multipath 为远程桌面等实时 TCP/UDP 应用提供多中继转发。访问端和发布端可通过多台独立中继并行传输。

### 同一目标的访问切换

同一个目标可同时服务多个访问端。每个访问端的 TCP 和 QUIC / UDP 分支组成自己的多路转发会话，发布端分别连接实际服务。转发程序只处理 TCP/UDP，由目标 Windows 处理同一远程桌面会话的接管和自动重连。

### RDP 自动重连开启时的实测

- 两台 Windows 访问机通过三台中继，用同一测试账号按 **A → B → A** 登录同一桌面。每次都建立了六条路径，从启动测试客户端到进入桌面分别用时 **3.28 秒、4.87 秒、2.24 秒**。
- 两次接管时，原访问机都收到 Windows 的「被另一连接替换」通知（原因码 `0x00000005`）。每次观察 15 秒，原访问机均为 0 次自动重连，接管后的访问机持续在线。

### 简化 TOML

发布端使用 `frpc.exe` 旁的 `frpc.toml`，Windows 访问端使用 `frpc-access.exe` 旁的 `frpc-access.toml`。解压后可直接运行。把多台中继写入各自的同一份 TOML。两端按程序名推断角色，可以省略 `version`、`role` 和中继显示名称。

```toml
[[relays]]
name = "中继 A"
endpoint = "relay-1.example.net:6500"

[[relays]]
udpAddress = "relay-2.example.net:6500"
tcpAddress = "relay-2.example.net:6501"

[[targets]]
name = "desktop"
localPort = 16388
credential = "REPLACE_DESKTOP_KEY"
```

这是访问端示例，应用连接 `127.0.0.1:16388`。发布端使用相同的目标名和密钥，远程桌面示例改填 `localPort = 3389`。发布端也可用 `local = "192.168.1.50:3389"` 指向局域网设备。把示例密钥替换为 frps 管理页生成的目标密钥，同一目标在两端和所有中继使用同一个值。

`endpoint` 同时启用 TCP / TLS 和 QUIC / UDP。端口不同时分别写 `udpAddress` 和 `tcpAddress`。只写 `udpAddress` 时仅使用 QUIC / UDP。

### Windows 访问端面板

- 双击 `frpc-access.exe`，也可以从系统托盘的「FRP 多中继连接」打开面板。
- 在「连接设置」添加、修改或移除中继。TCP 和 UDP 共用地址时，两个地址框填同一个值。点击「保存设置」写回当前 TOML。转发目标和密钥在 TOML 的 `[[targets]]` 中维护。
- 在「连接状态」上方选择本机转发目标，下方只显示它的分支。TCP 和 QUIC / UDP 共用该中继的显示名称。名称留空时各自显示 `IP:PORT`。关闭窗口后程序留在托盘，无本机转发时显示「待命」。

### frps 管理

在 **Proxies → Multi-Relay**，点击 **Copy [[relays]]** 获取当前中继的 TOML 配置。管理页还可查看 TCP/UDP 监听端口，以及生成、复制、查看、编辑和删除目标密钥。各中继独立维护。用 **Paste existing** 将同一目标的密钥录入其他中继。

增强版 frps 也可以在普通 FRP 控制端口接入官方 frpc，并使用 `frps.toml` 中的 `auth.token` 验证登录。

### 下载

- `FRP-Multipath-2.4.5.zip` 包含 Windows x64 访问端、发布端、Linux x64 和 Windows x64 中继，以及配置示例和部署指南。
- `FRP-Multipath-2.4.5-source.zip` 包含本次发布的源码。用 `SHA256SUMS.txt` 校验两个压缩包。

[README 与三端配置示例](https://github.com/ozil56/frp-multipath/blob/v2.4.5/README.md) · [部署指南](https://github.com/ozil56/frp-multipath/blob/v2.4.5/doc/multipath-setup.md) · [中继管理页说明](https://github.com/ozil56/frp-multipath/blob/v2.4.5/doc/multi-relay-management.md)
