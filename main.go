// clipstack —— Linux（X11/GTK）轻量级剪贴板历史管理工具。
//
// 后台守护进程持续监听剪贴板变化，保存文字与图片历史；
// 全局快捷键（默认 Super+V）在任意应用上方弹出历史面板，
// 键盘（↑/↓/Enter）或鼠标（滚轮/单击）选择后自动粘贴到当前光标处。
//
// 用法：
//
//	clipstack          前台运行（配合 systemd 用户服务或自启动桌面项）
//	clipstack --help   查看帮助
package main

import (
	"fmt"
	"os"

	"clipstack/internal/app"
	"clipstack/internal/config"
)

func usage() {
	fmt.Fprintf(os.Stderr, `clipstack %s —— 轻量级剪贴板历史管理工具（X11/GTK3）

用法：clipstack [选项]

选项：
  -h, --help      显示本帮助
  -v, --version   显示版本

配置文件：~/.config/clipstack/config.json
数据目录：~/.local/share/clipstack/

默认快捷键：Super+V 弹出/隐藏历史面板（可在配置文件修改）
面板交互：  ↑/↓ 移动高亮，Enter 粘贴所选，Escape 关闭，
            滚轮滚动，单击条目直接粘贴，面板失焦自动隐藏
`, config.Version)
}

func main() {
	for _, arg := range os.Args[1:] {
		switch arg {
		case "-h", "--help":
			usage()
			return
		case "-v", "--version":
			fmt.Printf("clipstack %s\n", config.Version)
			return
		default:
			fmt.Fprintf(os.Stderr, "未知参数 %q（--help 查看用法）\n", arg)
			os.Exit(2)
		}
	}

	// Wayland 会话下全局快捷键与模拟按键受限，提前告知。
	if os.Getenv("WAYLAND_DISPLAY") != "" && os.Getenv("DISPLAY") == "" {
		fmt.Fprintln(os.Stderr, "clipstack: 当前是纯 Wayland 会话，本工具依赖 X11（快捷键/模拟粘贴），无法运行。")
		fmt.Fprintln(os.Stderr, "           Linux Mint 默认 X11 会话不受影响。")
		os.Exit(1)
	}

	cfg := config.Load()
	if err := app.Run(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "clipstack: %v\n", err)
		os.Exit(1)
	}
}
