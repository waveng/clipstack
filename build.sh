#!/usr/bin/env bash
# clipstack 构建脚本（Linux Mint / Ubuntu 系发行版）
#
# 依赖（用系统包管理器安装一次即可）：
#   sudo apt install golang libgtk-3-dev libglib2.0-dev libx11-dev libxtst-dev
#
# 说明：
#   - 需要 CGO（gotk3 与 X11 绑定），因此构建机需安装上列开发包；
#   - 产物是单个静态链接 GTK/X11 动态库的二进制 bin/clipstack，
#     运行时只需要目标机上的 GTK3 运行库（Mint 桌面自带）。
set -euo pipefail
cd "$(dirname "$0")"

# 允许没有系统级 Go 的环境使用用户目录下的 SDK
if ! command -v go >/dev/null 2>&1; then
    if [ -x "$HOME/sdk/go/bin/go" ]; then
        export PATH="$HOME/sdk/go/bin:$PATH"
    else
        echo "错误：未找到 go，请安装 golang 或将 Go SDK 解压到 ~/sdk/go" >&2
        exit 1
    fi
fi

# 国内网络环境优先使用 goproxy.cn（可按需覆盖）
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
export GOSUMDB="${GOSUMDB:-off}"
export CGO_ENABLED=1

# 若系统缺少 GTK 开发库但存在用户态 sysroot（~/gtkdev/root），则启用它
if ! pkg-config --exists gtk+-3.0 xtst 2>/dev/null; then
    SY="$HOME/gtkdev/root"
    if [ -d "$SY/usr/include/gtk-3.0" ]; then
        export PKG_CONFIG_SYSROOT_DIR="$SY"
        export PKG_CONFIG_PATH="$SY/usr/lib/x86_64-linux-gnu/pkgconfig:$SY/usr/share/pkgconfig"
    else
        echo "错误：缺少 GTK3/X11 开发库，请先执行：sudo apt install libgtk-3-dev libglib2.0-dev libx11-dev libxtst-dev" >&2
        exit 1
    fi
fi

mkdir -p bin
go build -trimpath -ldflags="-s -w" -o bin/clipstack .
echo "构建完成：$(pwd)/bin/clipstack"
