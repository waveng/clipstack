// imgtool 把 assets/icon.svg 渲染成 hicolor 主题所需的各尺寸 PNG。
//
// 依赖 librsvg 的 gdk-pixbuf 加载器（Mint 默认安装），因此矢量母版
// 只需维护一份，位图由构建流程生成，避免手工导出多套尺寸不一致。
//
// 用法：imgtool <icon.svg> <输出目录>
// 输出：<输出目录>/<size>x<size>/apps/clipstack.png（同时生成 clipstack.svg 母版副本）
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/gotk3/gotk3/gdk"
)

// sizes 覆盖 freedesktop 图标主题的常用尺寸，以及面板栏 22/24。
var sizes = []int{16, 22, 24, 32, 48, 64, 96, 128, 256, 512}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "用法: imgtool <icon.svg> <输出目录>")
		os.Exit(2)
	}
	src, outDir := os.Args[1], os.Args[2]

	// 以最大尺寸为基准解码一次，再逐级缩放，避免重复解析矢量。
	base, err := gdk.PixbufNewFromFileAtScale(src, 512, 512, true)
	if err != nil {
		fmt.Fprintf(os.Stderr, "imptool: 无法解码 %s（需要 librsvg 的 gdk-pixbuf 加载器）: %v\n", src, err)
		os.Exit(1)
	}
	defer base.Unref()

	for _, s := range sizes {
		// 小尺寸直接从 512 高质量缩放，保持线条清晰。
		scaled := base
		if s != 512 {
			scaled, err = base.ScaleSimple(s, s, gdk.INTERP_BILINEAR)
			if err != nil {
				fmt.Fprintf(os.Stderr, "imptool: 缩放 %d 失败: %v\n", s, err)
				os.Exit(1)
			}
		}
		dir := filepath.Join(outDir, fmt.Sprintf("%dx%d", s, s), "apps")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			fmt.Fprintf(os.Stderr, "imptool: %v\n", err)
			os.Exit(1)
		}
		dst := filepath.Join(dir, "clipstack.png")
		if err := scaled.SavePNG(dst, 9); err != nil {
			fmt.Fprintf(os.Stderr, "imptool: 保存 %s 失败: %v\n", dst, err)
			os.Exit(1)
		}
		if s != 512 {
			scaled.Unref()
		}
		fmt.Printf("  %-6s %dx%d\n", dst, s, s)
	}

	// 可缩放图标也装进主题，供高分屏/启动器按需取用。
	svgDir := filepath.Join(outDir, "scalable", "apps")
	if err := os.MkdirAll(svgDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "imptool: %v\n", err)
		os.Exit(1)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		fmt.Fprintf(os.Stderr, "imptool: %v\n", err)
		os.Exit(1)
	}
	if err := os.WriteFile(filepath.Join(svgDir, "clipstack.svg"), data, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "imptool: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("  %-6s %s\n", filepath.Join(svgDir, "clipstack.svg"), "scalable")
}
