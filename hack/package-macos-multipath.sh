#!/usr/bin/env bash
set -euo pipefail

version="${1:-v2.4.5-macos.2}"
root="$(cd "$(dirname "$0")/.." && pwd)"
outdir="${2:-$root/release/macos}"
mkdir -p "$outdir"
outdir="$(cd "$outdir" && pwd)"
pkg_name="FRP-Multipath-${version}-darwin-arm64"
zip_name="${pkg_name}.zip"

cd "$root"

go test -count=1 ./cmd/frp-mp ./pkg/multipath

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
stage="$work/$pkg_name"
mkdir -p "$stage/licenses"

CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags="-s -w -X main.releaseVersion=${version#v}" -o "$stage/frpc-access" ./cmd/frp-mp
cp "$stage/frpc-access" "$stage/frpc"
chmod 755 "$stage/frpc-access" "$stage/frpc"

/usr/bin/codesign --verify --strict "$stage/frpc-access"
/usr/bin/codesign --verify --strict "$stage/frpc"

cp "$root/LICENSE" "$stage/LICENSE"
cp "$root/NOTICE" "$stage/NOTICE"

go_root="$(go env GOROOT)"
cp "$go_root/LICENSE" "$stage/licenses/Go-LICENSE.txt"
cp "$go_root/PATENTS" "$stage/licenses/Go-PATENTS.txt"
go version -m "$stage/frpc-access" |
    awk '$1 == "dep" {print $2, $3}' >"$stage/licenses/modules.txt"
test -s "$stage/licenses/modules.txt"
while read -r module module_version; do
    module_dir="$(go list -m -f '{{if .Replace}}{{.Replace.Dir}}{{else}}{{.Dir}}{{end}}' "$module")"
    test -n "$module_dir"
    license_dir="$stage/licenses/${module//\//__}"
    mkdir -p "$license_dir"
    if ! test -f "$module_dir/LICENSE"; then
        printf 'Missing LICENSE for %s %s\n' "$module" "$module_version" >&2
        exit 1
    fi
    cp "$module_dir/LICENSE" "$license_dir/"
    for notice in NOTICE PATENTS COPYRIGHT COPYING; do
        if test -f "$module_dir/$notice"; then
            cp "$module_dir/$notice" "$license_dir/"
        fi
    done
done <"$stage/licenses/modules.txt"

cat >"$stage/frpc-access.example.toml" <<'EOF'
# FRP Multipath macOS 访问端示例配置（同时支持 Windows RDP 与 Mac 高性能屏幕共享）
# 实际使用时请替换为自己的中继地址、目标名称和 64 位十六进制密钥，并执行：chmod 600 frpc-access.toml

[[relays]]
name = "中继 A"
endpoint = "relay-1.example.net:6500"

[[relays]]
name = "中继 B"
endpoint = "relay-2.example.net:6500"

# 示例 1：连接远端 Windows（Windows 端使用上游 v2.4.5 frpc.exe 发布 3389）
[[targets]]
name = "windows-desktop"
localPort = 16388
credential = "REPLACE_WITH_64_HEX_WINDOWS_CREDENTIAL"

# 示例 2：连接远端 Mac 高性能屏幕共享（被控 Mac mini 使用本包内的 frpc 发布 5900）
[[targets]]
name = "mac-mini"
mode = "mac-screen"
local = "10.77.61.1:5900"
credential = "REPLACE_WITH_64_HEX_MAC_CREDENTIAL"
EOF

cat >"$stage/frpc-mac-screen.example.toml" <<'EOF'
# FRP Multipath Mac mini 发布端示例配置（macOS 原生高性能屏幕共享）
# 实际使用时请替换为自己的中继地址、目标名称和 64 位十六进制密钥，并执行：chmod 600 frpc.toml

[[relays]]
name = "中继 A"
endpoint = "relay-1.example.net:6500"

[[relays]]
name = "中继 B"
endpoint = "relay-2.example.net:6500"

[[targets]]
name = "mac-mini"
mode = "mac-screen"
localPort = 5900
credential = "REPLACE_WITH_64_HEX_MAC_CREDENTIAL"
EOF

cat >"$stage/README-macos.txt" <<'EOF'
FRP Multipath Apple Silicon macOS 统一发行包
==========================================

本压缩包同时提供两个角色（同一二进制按文件名推断默认角色）：
- frpc-access：Mac 访问端，可连接远端 Windows（Windows App RDP）与远端 Mac（原生「高性能」屏幕共享）。
- frpc：Mac 被控端（Mac mini）发布端，用于发布本机 macOS 屏幕共享服务（5900）。

兼容性说明：
- 中继（frps）和 Windows 发布端（frpc.exe）可继续使用上游 ozil56/frp-multipath v2.4.5 原版程序，无需升级。

一、访问远端 Windows 或 Mac（在 MacBook 上执行）
1. 将配置放到当前目录并命名为 frpc-access.toml（可参考 frpc-access.example.toml）：
   chmod 600 ./frpc-access.toml
   ./frpc-access check -c ./frpc-access.toml
2. 连接指定目标（若仅有一个目标可省略 -target）：
   ./frpc-access connect -c ./frpc-access.toml -target windows-desktop
   ./frpc-access connect -c ./frpc-access.toml -target mac-mini
   - Windows 目标启动或复用后台转发，并自动打开 Microsoft Windows App。关闭发起连接的终端后可继续使用。
   - 在 Windows App 的「设备」中保存本机入口（例如 127.0.0.1:16388）和 Windows 登录凭据。后台转发运行时可双击该设备连接。
   - mac-screen 目标仅在创建临时点对点网卡（默认 10.77.61.1）时申请本机 sudo 权限，随后立即降权为普通用户并打开原生「屏幕共享」。
3. 用 ./frpc-access status -c ./frpc-access.toml 查看多路分支状态。Windows 目标用 ./frpc-access stop -c ./frpc-access.toml 停止；mac-screen 目标在启动窗口按 Control+C 停止。

二、发布本机 Mac 屏幕共享（在被控 Mac mini 上执行）
1. 在「系统设置 -> 通用 -> 共享」开启「屏幕共享」。
2. 参考 frpc-mac-screen.example.toml 准备 frpc.toml：
   chmod 600 ./frpc.toml
   ./frpc check -c ./frpc.toml
   ./frpc run -c ./frpc.toml
   无需 sudo 权限。

三、校验说明
将 SHA256SUMS.txt 与未解压的 ZIP 放在同一目录执行：
  shasum -a 256 -c SHA256SUMS.txt
本包使用临时签名，未做 Apple Developer ID 签名或 Apple 公证。macOS 首次运行可能提示无法验证开发者。
Apple 的打开说明：https://support.apple.com/zh-cn/102445
EOF

chmod 600 "$stage/frpc-access.example.toml" "$stage/frpc-mac-screen.example.toml"
chmod 644 "$stage/README-macos.txt" "$stage/LICENSE" "$stage/NOTICE"

rm -f "$outdir/$zip_name"
(cd "$work" && /usr/bin/zip -rq "$outdir/$zip_name" "$pkg_name")
(cd "$outdir" && /usr/bin/shasum -a 256 "$zip_name" > SHA256SUMS.txt)

echo "Built $outdir/$zip_name"
cat "$outdir/SHA256SUMS.txt"
