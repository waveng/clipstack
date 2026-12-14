#!/usr/bin/env bash
# clipstack 打包脚本：生成 deb 与 AppImage。
#
# 前置：先运行 ./build.sh 生成 bin/clipstack；assets/icons 下有多尺寸图标。
# 产物（VERSION 取自 internal/config/config.go）：
#   dist/clipstack_<VERSION>_amd64.deb        —— deb 包（双击或 apt install 安装）
#   dist/clipstack-<VERSION>-x86_64.AppImage  —— 免安装单文件（chmod +x 后直接运行）
#
# 说明：
#   - 两者的运行时依赖均为目标机的 GTK3 / X11 运行库
#     （Linux Mint 桌面默认自带 libgtk-3-0、libxtst6、libx11-6）；
#   - AppImage 使用官方 type2 runtime + mksquashfs 组装，不捆绑系统库。
set -euo pipefail
cd "$(dirname "$0")"

VERSION=$(grep -oP 'const Version = "\K[0-9.]+' internal/config/config.go)
APPIMAGE_RUNTIME="${APPIMAGE_RUNTIME:-/tmp/appimage-runtime}"

if [ ! -x bin/clipstack ]; then
    echo "错误：bin/clipstack 不存在，请先运行 ./build.sh" >&2
    exit 1
fi
RUNTIME_URL="https://github.com/AppImage/type2-runtime/releases/download/continuous/runtime-x86_64"
if [ ! -f "$APPIMAGE_RUNTIME" ]; then
    echo "提示：未找到 AppImage runtime（$APPIMAGE_RUNTIME），尝试下载…" >&2
    curl -sL --max-time 60 -o "$APPIMAGE_RUNTIME" "$RUNTIME_URL"
fi
# runtime 必须是完整的 ELF：section header 表（e_shoff + e_shnum*e_shentsize）
# 落在文件末尾。官方 continuous runtime 会带一张表，AppImage 启动时要靠它
# 定位 squashfs；若只保留了前 190KB（例如按第一个 hsqs 字面量截断），
# 拼出来的 AppImage 会在启动时直接 SIGSEGV 且无任何输出。
python3 - "$APPIMAGE_RUNTIME" <<'PY' || exit 1
import struct, sys
p = sys.argv[1]
d = open(p, 'rb').read()
if len(d) < 64 or d[:4] != b'\x7fELF':
    sys.exit("错误：AppImage runtime 不是 ELF 文件：%s" % p)
e_shoff, = struct.unpack_from('<Q', d, 0x28)
e_shentsize, e_shnum = struct.unpack_from('<HH', d, 0x3a)
end = e_shoff + e_shentsize * e_shnum
if end > len(d):
    sys.exit("错误：AppImage runtime 不完整（%d 字节，section header 需到 %d 字节）；\n"
             "请重新下载完整 runtime 或从已发布的 AppImage 提取前 %d 字节" % end)
PY

STAGE=$(mktemp -d)
trap 'rm -rf "$STAGE"' EXIT
mkdir -p dist

# --------------------------------------------------------------------------
# 1) deb 包
# --------------------------------------------------------------------------
DEB="$STAGE/deb"
install -Dm755 bin/clipstack            "$DEB/usr/bin/clipstack"
install -Dm644 dist/clipstack.desktop   "$DEB/usr/share/applications/clipstack.desktop"
sed -i 's|Exec=.*|Exec=/usr/bin/clipstack|; s|TryExec=.*|TryExec=/usr/bin/clipstack|' \
    "$DEB/usr/share/applications/clipstack.desktop"
# 多尺寸 PNG 图标（桌面菜单/任务栏按需挑选尺寸）
for dir in assets/icons/*x*/apps; do
    size=$(basename "$(dirname "$dir")")
    install -Dm644 "$dir/clipstack.png" \
        "$DEB/usr/share/icons/hicolor/$size/apps/clipstack.png"
done
# 矢量图标：HiDPI 下的最佳来源（hicolor/scalable）
install -Dm644 assets/icons/scalable/apps/clipstack.svg \
    "$DEB/usr/share/icons/hicolor/scalable/apps/clipstack.svg"
# 旧式 pixmaps 兜底（部分老桌面/启动器只查这里）
install -Dm644 assets/icons/256x256/apps/clipstack.png \
    "$DEB/usr/share/pixmaps/clipstack.png"
mkdir -p "$DEB/DEBIAN" "$DEB/usr/share/doc/clipstack"
cat > "$DEB/DEBIAN/control" <<EOF
Package: clipstack
Version: $VERSION
Section: utils
Priority: optional
Architecture: amd64
Depends: libgtk-3-0, libxtst6, libx11-6, libglib2.0-0, hicolor-icon-theme
Maintainer: wangbo <wangbo@local>
Description: 轻量级剪贴板历史管理工具
 全局快捷键唤起历史面板，支持文本/图片/文件条目、键盘导航与
 自动回贴；托盘常驻（SNI 协议），提供主题/透明度/字体/快捷键设置。
EOF
# 与仓库根 LICENSE（MIT）保持一致；旧文案「仅供个人使用」与开源分发冲突。
cat > "$DEB/usr/share/doc/clipstack/copyright" <<'EOF'
Format: https://www.debian.org/doc/packaging-manuals/copyright-format/1.0/
Upstream-Name: clipstack
Source: https://github.com/waveng/clipstack

Files: *
Copyright: 2026 clipstack contributors
License: MIT
 Permission is hereby granted, free of charge, to any person obtaining a copy
 of this software and associated documentation files (the "Software"), to deal
 in the Software without restriction, including without limitation the rights
 to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
 copies of the Software, and to permit persons to whom the Software is
 furnished to do so, subject to the following conditions:
 The above copyright notice and this permission notice shall be included in
 all copies or substantial portions of the Software.
 THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND.
EOF
chmod 644 "$DEB/usr/share/doc/clipstack/copyright"

# 安装/卸载后刷新图标缓存与桌面数据库：
# Cinnamon 菜单通过 GtkIconTheme 按名字查询 Icon=clipstack，若不刷新
# hicolor 的 icon-theme.cache，新装图标可能查不到而显示灰色通用图标。
cat > "$DEB/DEBIAN/postinst" <<'EOF'
#!/bin/sh
set -e
if command -v gtk-update-icon-cache >/dev/null 2>&1; then
    gtk-update-icon-cache -q -t -f /usr/share/icons/hicolor >/dev/null 2>&1 || true
fi
if command -v update-desktop-database >/dev/null 2>&1; then
    update-desktop-database -q /usr/share/applications >/dev/null 2>&1 || true
fi
exit 0
EOF
cp "$DEB/DEBIAN/postinst" "$DEB/DEBIAN/postrm"
chmod 755 "$DEB/DEBIAN/postinst" "$DEB/DEBIAN/postrm"

dpkg-deb --build --root-owner-group "$DEB" \
    "dist/clipstack_${VERSION}_amd64.deb" 2>/dev/null
echo "已生成 dist/clipstack_${VERSION}_amd64.deb"

# --------------------------------------------------------------------------
# 2) AppImage
# --------------------------------------------------------------------------
APP="$STAGE/AppDir"
mkdir -p "$APP/usr/bin" "$APP/usr/share/icons/hicolor" "$APP/usr/share/applications"
install -m755 bin/clipstack "$APP/usr/bin/clipstack"
cp dist/clipstack.desktop "$APP/clipstack.desktop"
cp dist/clipstack.desktop "$APP/usr/share/applications/clipstack.desktop"
# AppImage 桌面入口使用相对 Exec（AppRun 保证 PATH 可达）
# TryExec 直接删除而不留空值，空 TryExec 会被 desktop-file-validate 判为非法。
sed -i '/^TryExec=/d; s|^Exec=.*|Exec=clipstack|' "$APP/clipstack.desktop"
sed -i '/^TryExec=/d; s|^Exec=.*|Exec=clipstack|' "$APP/usr/share/applications/clipstack.desktop"
for dir in assets/icons/*x*/apps; do
    size=$(basename "$(dirname "$dir")")
    mkdir -p "$APP/usr/share/icons/hicolor/$size/apps"
    cp "$dir/clipstack.png" "$APP/usr/share/icons/hicolor/$size/apps/clipstack.png"
done
mkdir -p "$APP/usr/share/icons/hicolor/scalable/apps"
cp assets/icons/scalable/apps/clipstack.svg \
    "$APP/usr/share/icons/hicolor/scalable/apps/clipstack.svg"
# .DirIcon 用最大数值尺寸图标作为入口
biggest=$(ls -v assets/icons | grep -E '^[0-9]+x[0-9]+$' | tail -1)
cp "assets/icons/$biggest/apps/clipstack.png" "$APP/.DirIcon"
# AppRun：转发到真实二进制
cat > "$APP/AppRun" <<'EOF'
#!/usr/bin/env bash
exec "$(dirname "$(readlink -f "$0")")/usr/bin/clipstack" "$@"
EOF
chmod +x "$APP/AppRun"

# 组装 squashfs 并前置 type2 runtime
#
# 压缩算法必须与 runtime 匹配：官方 type2-runtime 只内置 zlib/zstd 解压，
# 用 -comp xz 生成的 AppImage 会在运行时报告
# “Squashfs image uses xz compression, this version supports only zlib, zstd”
# 而无法挂载（表现为双击毫无反应）。
SQ="$STAGE/clipstack.squashfs"
mksquashfs "$APP" "$SQ" -all-root -noappend -comp zstd -Xcompression-level 19 -no-xattrs >/dev/null
cat "$APPIMAGE_RUNTIME" "$SQ" > "dist/clipstack-$VERSION-x86_64.AppImage"
chmod +x "dist/clipstack-$VERSION-x86_64.AppImage"
echo "已生成 dist/clipstack-$VERSION-x86_64.AppImage"
