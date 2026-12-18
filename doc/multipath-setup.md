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

## 在 Windows 启动两端

- 在目标电脑放置 `windows-frpc\frpc.exe` 和对应 `publisher-*` 目录的 `frpc.toml`，双击程序。
- 在访问电脑放置 `windows-access\frpc-access.exe` 和 `access\frpc-access.toml`，双击程序。也可以从系统托盘里的「FRP 多中继连接」重新打开面板。
- 打开远程桌面 `mstsc /v:127.0.0.1:16388`，用目标电脑的 Windows 账号登录。发布包的 `examples\rdp` 有可选的远程桌面快捷方式。

程序读取同目录、同名的 TOML，并按程序名推断角色。发布端使用 `frpc.exe`，访问端使用 `frpc-access.exe`。若需要显式指定配置，可使用 `.\frpc.exe run -c .\frpc.toml`，或先执行 `.\frpc.exe check -c .\frpc.toml` 检查（退出码 `0` 表示通过）。

如需在管理员 PowerShell 注册开机启动服务，可直接指向原目录的程序及配置。

```powershell
$exe = (Resolve-Path .\frpc.exe).Path
$cfg = (Resolve-Path .\frpc.toml).Path
$command = '"{0}" service -name FRPMultipath -c "{1}"' -f $exe, $cfg
New-Service -Name FRPMultipath -BinaryPathName $command -StartupType Automatic
Start-Service FRPMultipath
```

访问端使用 `frpc-access.exe` 和 `frpc-access.toml`。程序以高权限服务账户运行时，只有管理员应能修改程序和配置。需要随用户登录显示托盘时，可在该用户的 `shell:startup` 中放一个指向同一程序、参数为 `tray` 的快捷方式。

## macOS 访问端

按[构建说明](../BUILD-MULTIPATH.txt)生成 `frpc-access`。在程序旁创建 `frpc-access.toml`，也可以复制已有的访问端配置。沿用原来的中继地址、目标名和密钥。若引用了证书文件，保留它们相对配置文件的路径。

例如，发布机将 `ssh` 指向本机的 SSH 服务，将 `echo` 指向同时支持 TCP 和 UDP 的回显服务。在 Mac 上为两个目标分配不同的空闲端口。将下例中的中继地址和密钥替换为部署时生成的值。

```toml
[[relays]]
endpoint = "relay-1.example.net:6500"

[[relays]]
endpoint = "relay-2.example.net:6500"

[[targets]]
name = "ssh"
localPort = 10022
credential = "REPLACE_SSH_KEY"

[[targets]]
name = "echo"
localPort = 17007
credential = "REPLACE_ECHO_KEY"
```

在程序目录运行 `chmod 600 ./frpc-access.toml`，再执行 `./frpc-access check` 检查配置。退出码为 0 表示配置通过检查。端口是否可用在代理启动时确认。使用其他配置路径时，给每条命令加上相同的 `-c /path/to/access.toml`。

| 操作 | 命令 | 行为 |
|---|---|---|
| 前台运行 | `./frpc-access run` | 显示监听地址，按 Control+C 停止。直接运行程序也会进入前台。 |
| 后台运行 | `./frpc-access start` | 在当前 macOS 图形登录会话中使用用户级 `launchd`，重复执行会复用已有代理。 |
| 查询状态 | `./frpc-access status` | 显示进程号、目标、监听地址和各中继分支的状态与流量。 |
| 停止后台代理 | `./frpc-access stop` | 释放该配置的后台监听端口，不影响前台运行的代理。 |

前台和后台都启动配置中的全部目标。同一配置目录只能运行一个代理，切换运行方式前请先停止原来的进程。后台代理在关闭终端后继续运行，注销后需要再次启动。

上例启动成功后，可运行 `ssh -p 10022 user@127.0.0.1`，或用自己的 TCP/UDP 客户端连接 `127.0.0.1:17007`。代理只显示监听地址，由用户自行选择应用。监听就绪后，首次访问才会按需连接中继。客户端退出后，本机端口继续接受新连接。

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
- `localPort` 使用 `127.0.0.1`。发布端也可以用 `local = "192.168.1.50:3389"` 连接可达的局域网服务。访问端的 `local` 始终是回环监听，例如 `127.0.0.1:16388` 或 `[::1]:16388`。
- 在 frps 管理页的 **Proxies → Multi-Relay → Relay connection** 可查看本机监听端口，再点击 **Copy [[relays]]**。默认使用管理页的域名，可改为客户端实际使用的主机名或 IP。如果做了外部端口映射，请在复制后填入外部端口。

## 使用访问端面板

1. 打开「连接设置」，选择已有中继，或点击「添加中继」。填入 QUIC / UDP 和 TCP / TLS 地址。共用端口时在两个框中填相同地址，TCP / TLS 地址留空时仅使用 QUIC / UDP。共享密钥模式下可留空「服务器证书名称」。
2. 可为每台中继填写「显示名称（可选）」，也可点击「移除所选」。点击「保存设置」写回当前 TOML。目标及共享密钥在 TOML 的 `[[targets]]` 中维护。外部修改 TOML 后，点击「重新载入」更新面板中的设置。保存新的转发配置时，进程会重新加载，正在使用的连接可能中断。
3. 打开「连接状态」，在上方选择本机转发目标。下方显示它的中继分支、公网传输和状态。指定显示名称时，该中继的 TCP 和 QUIC / UDP 两条分支使用同一个名称。留空时显示分支的 `IP:PORT`。没有本地会话时显示「待命」。

关闭窗口会将面板隐藏到托盘。需要终止便携运行的程序时，从托盘菜单选择「退出」。

多个访问端可连接同一个目标，每个访问端独立使用配置的中继分支。目标应用负责处理各自的会话，例如 Windows 远程桌面由 Windows 负责桌面交接及自动重连。
