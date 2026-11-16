// icon.go —— 统一设置应用窗口图标。
//
// 托盘图标由 SNI 的 IconName/IconPixmap 提供，与这里无关；本文件解决的是
// 窗口侧（历史面板、设置窗口）以及任务栏/Alt-Tab 的图标：
//   - 名字优先：安装后图标位于 /usr/share/icons/hicolor/<size>/apps/clipstack.png，
//     交给 GtkIconTheme 按尺寸挑选，HiDPI 也能取到合适分辨率；
//   - 文件兜底：开发树直接运行或 AppImage 未做桌面集成时，主题里没有
//     “clipstack”，此时读取可执行文件旁的 PNG 设置默认图标。
package ui

import (
	"os"
	"path/filepath"

	"github.com/gotk3/gotk3/gtk"
)

// appIconName 必须与 .desktop 的 Icon= 以及安装到 hicolor 的文件名一致。
const appIconName = "clipstack"

// InstallDefaultIcon 设置进程级默认窗口图标（gtk.Init 之后、建窗前调用）。
func InstallDefaultIcon() {
	if theme, err := gtk.IconThemeGetDefault(); err == nil && theme.HasIcon(appIconName) {
		gtk.WindowSetDefaultIconName(appIconName)
		return
	}
	if p := iconFile(); p != "" {
		if err := gtk.WindowSetDefaultIconFromFile(p); err == nil {
			return
		}
	}
	// 最后仍设置名字：即使本机没有图标文件，也不会比不设置更差。
	gtk.WindowSetDefaultIconName(appIconName)
}

// iconFile 返回磁盘上可用的应用图标文件（优先 256px）。
//
// 查找顺序覆盖三种运行形态：
//   - deb 安装：/usr/bin/clipstack → /usr/share/icons/hicolor/256x256/apps/clipstack.png
//   - 开发树：  <repo>/bin/clipstack → <repo>/assets/icons/256x256/apps/clipstack.png
//   - AppImage：<AppDir>/usr/bin/clipstack → <AppDir>/usr/share/icons/...
func iconFile() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	dir := filepath.Dir(exe)
	rels := []string{
		filepath.Join("..", "share", "icons", "hicolor", "256x256", "apps", appIconName+".png"),
		filepath.Join("..", "share", "icons", "hicolor", "128x128", "apps", appIconName+".png"),
		filepath.Join("..", "assets", "icons", "256x256", "apps", appIconName+".png"),
		filepath.Join("..", "..", "assets", "icons", "256x256", "apps", appIconName+".png"),
	}
	for _, rel := range rels {
		p := filepath.Join(dir, rel)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}
