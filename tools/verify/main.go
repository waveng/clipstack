// verify 是 clipstack 的自动化验证工具（不是交付给最终用户的一部分，
// 用于回归验证剪贴板链路与按键链路是否工作正常）。
//
// 用法：
//
//	verify set-text <内容>     把文本写入系统剪贴板
//	verify get-text            读取并打印当前剪贴板文本
//	verify set-image <w> <h>   生成纯色测试图并写入剪贴板
//	verify press <keysym...>   依次模拟按键（press+release），
//	                           keysym 用 x11.Keysym* 常量数值或字符
//	verify ctrl-v              模拟 Ctrl+V
package main

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/gotk3/gotk3/gdk"
	"github.com/gotk3/gotk3/glib"
	"github.com/gotk3/gotk3/gtk"

	"clipstack/internal/x11"
)

func main() {
	gtk.Init(nil)
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "set-text":
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "用法: verify set-text <内容>")
			os.Exit(2)
		}
		setText(os.Args[2])
	case "get-text":
		getText()
	case "set-image":
		w, h := 320, 200
		if len(os.Args) >= 4 {
			w, _ = strconv.Atoi(os.Args[2])
			h, _ = strconv.Atoi(os.Args[3])
		}
		setImage(w, h)
	case "press":
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "用法: verify press <keysym>...（如 0xffeb 118）")
			os.Exit(2)
		}
		pressKeys(os.Args[2:])
	case "ctrl-v":
		ctrlV()
	case "grabtest":
		grabTest()
	case "combo":
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "用法: verify combo <修饰键keysym...> <主键keysym>")
			os.Exit(2)
		}
		combo(os.Args[2:])
	case "focus":
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "用法: verify focus <窗口标题>")
			os.Exit(2)
		}
		focusWindow(os.Args[2])
	case "pos":
		conn, err := x11.Open()
		if err != nil {
			fatal(err)
		}
		x, y := conn.QueryPointer()
		fmt.Printf("%d %d\n", x, y)
		conn.Close()
	case "click":
		if len(os.Args) < 4 {
			fmt.Fprintln(os.Stderr, "用法: verify click <x> <y> [button=1]")
			os.Exit(2)
		}
		x, _ := strconv.Atoi(os.Args[2])
		y, _ := strconv.Atoi(os.Args[3])
		btn := 1
		if len(os.Args) >= 5 {
			btn, _ = strconv.Atoi(os.Args[4])
		}
		clickAt(x, y, btn)
	case "move":
		if len(os.Args) < 4 {
			fmt.Fprintln(os.Stderr, "用法: verify move <x> <y>")
			os.Exit(2)
		}
		x, _ := strconv.Atoi(os.Args[2])
		y, _ := strconv.Atoi(os.Args[3])
		moveTo(x, y)
	case "icon":
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "用法: verify icon <图标名> [尺寸=48]")
			os.Exit(2)
		}
		size := 48
		if len(os.Args) >= 4 {
			size, _ = strconv.Atoi(os.Args[3])
		}
		lookupIcon(os.Args[2], size)
	case "clickhold":
		if len(os.Args) < 6 {
			fmt.Fprintln(os.Stderr, "用法: verify clickhold <x> <y> <button> <hold_ms>")
			os.Exit(2)
		}
		x, _ := strconv.Atoi(os.Args[2])
		y, _ := strconv.Atoi(os.Args[3])
		btn, _ := strconv.Atoi(os.Args[4])
		hold, _ := strconv.Atoi(os.Args[5])
		clickHoldAt(x, y, btn, hold)
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "用法: verify set-text <内容> | get-text | set-image [w h] | press <keysym>... | ctrl-v | grabtest | combo <mods...> <key> | focus <标题>")
}

// focusWindow 按标题查找顶层窗口并强制赋焦（诊断焦点问题用）。
func focusWindow(title string) {
	conn, err := x11.Open()
	if err != nil {
		fatal(err)
	}
	defer conn.Close()
	xid := conn.FindToplevelByTitle(title)
	if xid == 0 {
		fmt.Fprintln(os.Stderr, "verify: 未找到标题为", strconv.Quote(title), "的窗口")
		os.Exit(1)
	}
	conn.RaiseWindow(xid)
	conn.SetInputFocus(xid)
	fmt.Fprintf(os.Stderr, "verify: 已聚焦窗口 %s xid=0x%x\n", title, xid)
}

// clickAt 把指针移到 (x,y) 并模拟点击（button 1=左 2=中 3=右）。
func clickAt(x, y, button int) {
	conn, err := x11.Open()
	if err != nil {
		fatal(err)
	}
	defer conn.Close()
	conn.Click(x, y, button)
	fmt.Fprintf(os.Stderr, "verify: 已点击 (%d,%d) button=%d\n", x, y, button)
}

func moveTo(x, y int) {
	conn, err := x11.Open()
	if err != nil {
		fatal(err)
	}
	defer conn.Close()
	conn.MoveTo(x, y)
	fmt.Fprintf(os.Stderr, "verify: 指针移到 (%d,%d)\n", x, y)
}

func clickHoldAt(x, y, button, holdMs int) {
	conn, err := x11.Open()
	if err != nil {
		fatal(err)
	}
	defer conn.Close()
	conn.ClickHold(x, y, button, holdMs)
	fmt.Fprintf(os.Stderr, "verify: 按住点击 (%d,%d) button=%d hold=%dms\n", x, y, button, holdMs)
}

// lookupIcon 用 GtkIconTheme 按名字查图标，验证安装后桌面能解析 Icon=clipstack。
func lookupIcon(name string, size int) {
	gtk.Init(nil)
	theme, err := gtk.IconThemeGetDefault()
	if err != nil {
		fatal(err)
	}
	fmt.Printf("主题包含图标 %q: %v\n", name, theme.HasIcon(name))
	pix, err := theme.LoadIcon(name, size, gtk.IconLookupFlags(0))
	if err != nil {
		fmt.Printf("按 %dpx 加载失败: %v\n", size, err)
		os.Exit(1)
	}
	defer pix.Unref()
	fn, _ := pix.GetOption("filename")
	fmt.Printf("加载成功: %dx%d  文件=%s\n", pix.GetWidth(), pix.GetHeight(), fn)
}

func clipboard() *gtk.Clipboard {
	display, err := gdk.DisplayGetDefault()
	if err != nil {
		fatal(err)
	}
	clip, err := gtk.ClipboardGetForDisplay(display, gdk.SELECTION_CLIPBOARD)
	if err != nil {
		fatal(err)
	}
	return clip
}

// quitAfter 在 GTK 主循环跑 enoughMs 后退出（让 selection 所有权声明生效）。
func quitAfter(ms uint) {
	glib.TimeoutAdd(ms, func() bool {
		gtk.MainQuit()
		return false
	})
	gtk.Main()
}

func setText(text string) {
	clipboard().SetText(text)
	// 稍等让本进程真正接管 CLIPBOARD 所有权并处理完 owner-change
	quitAfter(500)
	fmt.Fprintln(os.Stderr, "verify: 已写入文本", strconv.Quote(text))
}

func getText() {
	text, err := clipboard().WaitForText()
	if err != nil {
		fatal(err)
	}
	fmt.Println(text)
}

func setImage(w, h int) {
	pix, err := gdk.PixbufNew(gdk.COLORSPACE_RGB, false, 8, w, h)
	if err != nil {
		fatal(err)
	}
	pix.Fill(0x2f5bb7ff) // 纯蓝测试图
	clipboard().SetImage(pix)
	quitAfter(1500) // 图片转换链路比文本慢，留足 owner 存活时间
	fmt.Fprintf(os.Stderr, "verify: 已写入测试图片 %dx%d\n", w, h)
}

func pressKeys(args []string) {
	conn, err := x11.Open()
	if err != nil {
		fatal(err)
	}
	defer conn.Close()
	for _, a := range args {
		ks, err := strconv.ParseUint(a, 0, 32)
		if err != nil {
			fatal(err)
		}
		kc := conn.Keycode(uint(ks))
		if kc == 0 {
			fatal(fmt.Errorf("keysym %s 无对应键码", a))
		}
		conn.FakeKey(kc, true)
		time.Sleep(40 * time.Millisecond)
		conn.FakeKey(kc, false)
		time.Sleep(60 * time.Millisecond)
		fmt.Fprintf(os.Stderr, "verify: 已模拟按键 keysym=%s keycode=%d\n", a, kc)
	}
}

func ctrlV() {
	conn, err := x11.Open()
	if err != nil {
		fatal(err)
	}
	defer conn.Close()
	conn.FakeCtrlV()
	fmt.Fprintln(os.Stderr, "verify: 已模拟 Ctrl+V")
}

// combo 模拟组合键：按住前面的修饰键，按+松主键，再逆序松开修饰键。
func combo(args []string) {
	conn, err := x11.Open()
	if err != nil {
		fatal(err)
	}
	defer conn.Close()
	keycodes := make([]uint, 0, len(args))
	for _, a := range args {
		ks, err := strconv.ParseUint(a, 0, 32)
		if err != nil {
			fatal(err)
		}
		kc := conn.Keycode(uint(ks))
		if kc == 0 {
			fatal(fmt.Errorf("keysym %s 无对应键码", a))
		}
		keycodes = append(keycodes, kc)
	}
	for _, kc := range keycodes[:len(keycodes)-1] {
		conn.FakeKey(kc, true)
		time.Sleep(40 * time.Millisecond)
	}
	last := keycodes[len(keycodes)-1]
	conn.FakeKey(last, true)
	time.Sleep(50 * time.Millisecond)
	conn.FakeKey(last, false)
	time.Sleep(50 * time.Millisecond)
	for i := len(keycodes) - 2; i >= 0; i-- {
		conn.FakeKey(keycodes[i], false)
		time.Sleep(40 * time.Millisecond)
	}
	fmt.Fprintln(os.Stderr, "verify: 已模拟组合键", args)
}

// grabTest 探测常用快捷键组合是否可被抢占（诊断 Super+V 冲突用）。
func grabTest() {
	conn, err := x11.Open()
	if err != nil {
		fatal(err)
	}
	defer conn.Close()
	combos := []string{"Super+v", "Super+p", "Ctrl+Alt+v", "Ctrl+Shift+v", "Super+Alt+v"}
	for _, c := range combos {
		mods, ks, err := x11.ParseHotkey(c)
		if err != nil {
			fmt.Printf("%-14s 解析失败: %v\n", c, err)
			continue
		}
		kc := conn.Keycode(ks)
		n := conn.GrabHotkey(kc, mods)
		if n > 0 {
			conn.UngrabHotkey(kc, mods)
		}
		status := "可用"
		if n == 0 {
			status = "被占用"
		}
		fmt.Printf("%-14s keycode=%-3d 抓取变体=%d  %s\n", c, kc, n, status)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "verify:", err)
	os.Exit(1)
}
