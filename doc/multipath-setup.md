# FRP Multipath 部署指南

访问端通过本机端口转发 TCP 和 UDP。本例使用一个 Windows RDP 目标、两台或更多中继。先在目标机上启用 RDP，确认拥有该电脑的登录权限。访问本机的 RDP 入口使用 `127.0.0.1:16388`，发布机上的本地目标使用 `127.0.0.1:3389`，中继示例端口是 TCP/UDP `6500`。部署其他应用时，填写相应的访问入口和后端地址。

## 生成三端配置

在 [v2.4.5](https://github.com/ozil56/frp-multipath/releases/tag/v2.4.5) 下载 `FRP-Multipath-2.4.5.zip` 并解压。可以在 [frps 管理页](multi-relay-management.md) 生成共享密钥，再按下文手工配置。需要一次生成三端配置时，将包根目录的 `deployment.example.json` 复制为 `deployment.json`，把中继地址和目标换成自己的，再用 PowerShell 从解压目录运行以下命令。输出目录应尚不存在。

```powershell
$p = Start-Process .\windows-frpc\frpc.exe -ArgumentList 'init -spec deployment.json -out private-profiles' -Wait -PassThru
$p.ExitCode
```

成功返回 `0`。生成的配置包含目标共享密钥，按生成目录分发给对应主机。发布端与访问端各有一份 TOML，其中可以列出所有中继。发布机换设备时，可复制原发布端的 EXE 和 TOML。先停止旧机上的同一目标，若新机的后端地址不同再修改 `local`。

## 配置中继

将相应系统的 `frps` 和生成的 `relay.json` 放在各台中继。给 `relay.json` 设置仅运行账户可读的权限。增强端口放行 TCP 和 UDP 两种协议，开放范围应符合服务商规则和实际访问来源。

Linux 中继的启动示例为 `./frps -c frps.toml --multipath-config relay.json`，Windows 为 `.\frps.exe -c frps.toml --multipath-config relay.json`。可将发布包内的 `frps.example.toml` 复制为 `frps.toml`，普通控制端口默认仅监听中继本机。对外开放普通控制端口时，参照 [上游 frps 示例](../conf/frps_full_example.toml) 设置监听和认证。

## 启动两端

- 在目标电脑放置 `windows-frpc\frpc.exe` 和对应 `publisher-*` 目录的 `frpc.toml`，双击程序。
- 在访问电脑放置 `windows-access\frpc-access.exe` 和 `access\frpc-access.toml`，双击程序。也可以从系统托盘里的「FRP 多中继连接」重新打开面板。
- 打开远程桌面 `mstsc /v:127.0.0.1:16388`，用目标电脑的 Windows 账号登录。发布包的 `examples\rdp` 有可选的远程桌面快捷方式。

程序读取同目录、同名的 TOML，并按程序名推断角色。发布端使用 `frpc.exe`，访问端使用 `frpc-access.exe`。若需要显式指定配置，可使用 `.\frpc.exe run -c .\frpc.toml`，或先执行 `.\frpc.exe check -c .\frpc.toml` 检查（退出码 `0` 表示通过）。

## 在 macOS 使用 Windows App

按 [源码构建说明](../BUILD-MULTIPATH.txt) 构建名为 `frpc-access` 的程序。把各台中继的地址、目标名和该目标的 FRP 密钥写入 `frpc-access.toml`，为 `localPort` 填一个 Mac 本机空闲端口，例如 `16388`。也可复用 Windows **访问端** TOML。配置放在私有目录，若引用了证书文件，复制时保留相对路径。

```sh
chmod 600 ./frpc-access.toml
./frpc-access check -c ./frpc-access.toml
./frpc-access connect -c ./frpc-access.toml
```

配置有多个访问目标时，追加 `-target desktop`，把 `desktop` 换成目标名。`connect` 在当前 macOS 登录会话中启动用户级后台转发。本机端口就绪后自动打开 Windows App，Windows 账号在 Windows App 中输入。重复连接同一个目标会复用后台转发，关闭发起连接的终端后可继续使用。

运行 `./frpc-access status -c ./frpc-access.toml` 查看转发状态，运行 `./frpc-access stop -c ./frpc-access.toml` 停止该配置的后台转发。使用同一份配置切换目标前，先停止当前转发。需要同时访问多个目标时，使用各自的配置目录和本机端口。

若希望重复连接时使用已保存的 Windows 登录凭据，打开 Windows App 的「设备」，添加一台电脑并将地址设为本机入口（如 `127.0.0.1:16388`）。在该设备的设置里选择或新增已保存的凭据，然后保存设备。后台转发运行期间，可直接双击该设备连接。FRP 目标密钥仍保存在 TOML，Windows 登录密码由 Windows App 管理。 [Microsoft 凭据设置](https://learn.microsoft.com/zh-cn/windows-app/user-account-settings-add-remove-manage)

使用仅含普通 RDP 目标的配置时，也可以运行 `./frpc-access run -c ./frpc-access.toml` 在前台调试，再在 RDP 应用中手工连接配置的回环地址，例如 `127.0.0.1:16388`。前台命令用 Control+C 停止。访问端按需连接中继，空闲时显示待命。

## macOS 高性能屏幕共享（mac-screen）

同一份 `frpc-access.toml` 可同时包含 Windows RDP 目标与 `mode = "mac-screen"` 目标。现有 v2.4.5 的 `frps` 中继和 Windows `frpc.exe` 可继续使用。Mac 两端的程序按源码构建说明获取。

1. **被控端（Mac mini）**：开启「系统设置 → 通用 → 共享 → 屏幕共享」。在 `frpc.toml` 中配置目标（无需 `sudo`）：

```toml
[[targets]]
name = "mac-mini"
mode = "mac-screen"
localPort = 5900
credential = "REPLACE_MAC_KEY"
```

使用构建出的 `frpc` 运行 `./frpc check -c ./frpc.toml` 和 `./frpc run -c ./frpc.toml`。程序自动选择非回环出口 IPv4 连接本机 Apple 服务，也可通过 `peer` 指定本机接口的 IPv4 地址。建连时预绑定 `5900–5902/UDP`，支持 Apple 服务端首发媒体包。

2. **访问端（MacBook）**：在 `frpc-access.toml` 添加相同目标名与密钥：

```toml
[[targets]]
name = "mac-mini"
mode = "mac-screen"
local = "10.77.61.1:5900"
credential = "REPLACE_MAC_KEY"
```

运行 `./frpc-access connect -c ./frpc-access.toml -target mac-mini`。程序先以普通用户校验配置与凭据，使用 `sudo` 创建临时点对点 `utun` 接口，再以原用户运行转发并打开「屏幕共享」。在系统应用中选择「高性能」登录。按 Control+C 结束转发并释放临时接口。

访问端的临时接口使用本机未占用的私有或 CGNAT IPv4 地址，末位须在 1–253。程序将下一个地址用作接口对端。高性能模式的部署示例使用系统要求的 UDP 5900、5901 和 5902。 [Apple 高性能屏幕共享要求](https://support.apple.com/guide/remote-desktop/apdf8e09f5a9/mac)

## Windows 开机启动

如需在管理员 PowerShell 注册开机启动服务，可直接指向原目录的程序及配置。

```powershell
$exe = (Resolve-Path .\frpc.exe).Path
$cfg = (Resolve-Path .\frpc.toml).Path
$command = '"{0}" service -name FRPMultipath -c "{1}"' -f $exe, $cfg
New-Service -Name FRPMultipath -BinaryPathName $command -StartupType Automatic
Start-Service FRPMultipath
```

访问端使用 `frpc-access.exe` 和 `frpc-access.toml`。程序以高权限服务账户运行时，只有管理员应能修改程序和配置。需要随用户登录显示托盘时，可在该用户的 `shell:startup` 中放一个指向同一程序、参数为 `tray` 的快捷方式。

## 简化 TOML

发布端和访问端各使用一个文件。每台中继使用一个 `[[relays]]`，每个转发目标使用一个 `[[targets]]`。下面以发布端为例，访问端使用同一目标名和密钥，把 `localPort` 改为访问机上的监听端口（例如 `16388`）。

```toml
[[relays]]
endpoint = "relay-1.example.net:6500"

[[relays]]
udpAddress = "relay-2.example.net:6500"
tcpAddress = "relay-2.example.net:6501"

[[targets]]
name = "desktop"
localPort = 3389
credential = "REPLACE_DESKTOP"
```

- 中继的 `name` 可选，省略时显示地址。目标的 `name` 必填，用于在发布端、访问端和中继之间匹配同一个目标。
- `endpoint` 同时启用 QUIC/UDP 和 TLS/TCP。分别配置时，`udpAddress` 指 QUIC/UDP，`tcpAddress` 指 TLS/TCP。只填写 `udpAddress` 时仅建立 QUIC 路径。
- 普通 RDP 目标的 `localPort` 使用 `127.0.0.1`。发布端也可以用 `local = "192.168.1.50:3389"` 连接可达的局域网服务。RDP 访问端的 `local` 使用回环地址，例如 `127.0.0.1:16388` 或 `[::1]:16388`。`mac-screen` 访问端使用临时接口地址，例如 `10.77.61.1:5900`。
- 在 frps 管理页的 **Proxies → Multi-Relay → Relay connection** 可查看本机监听端口，再点击 **Copy [[relays]]**。默认使用管理页的域名，可改为客户端实际使用的主机名或 IP。如果做了外部端口映射，请在复制后填入外部端口。

## 使用访问端面板

1. 打开「连接设置」，选择已有中继，或点击「添加中继」。填入 QUIC / UDP 和 TCP / TLS 地址。共用端口时在两个框中填相同地址，TCP / TLS 地址留空时仅使用 QUIC / UDP。共享密钥模式下可留空「服务器证书名称」。
2. 可为每台中继填写「显示名称（可选）」，也可点击「移除所选」。点击「保存设置」写回当前 TOML。目标及共享密钥在 TOML 的 `[[targets]]` 中维护。外部修改 TOML 后，点击「重新载入」更新面板中的设置。保存新的转发配置时，进程会重新加载，正在使用的连接可能中断。
3. 打开「连接状态」，在上方选择本机转发目标。下方显示它的中继分支、公网传输和状态。指定显示名称时，该中继的 TCP 和 QUIC / UDP 两条分支使用同一个名称。留空时显示分支的 `IP:PORT`。没有本地会话时显示「待命」。

关闭窗口会将面板隐藏到托盘。需要终止便携运行的程序时，从托盘菜单选择「退出」。

多个访问端可连接同一个目标，每个访问端独立使用配置的中继分支。目标应用负责处理各自的会话，例如 Windows 远程桌面由 Windows 负责桌面交接及自动重连。
