// clipfeed 向系统剪贴板写入一段文本并短暂驻留（让其他程序有时间取走内容）。
// 仅用于自动化验证：构造历史条目。
//
// 用法：clipfeed "文本"
package main

import (
	"fmt"
	"os"
	"time"

	"github.com/gotk3/gotk3/gdk"
	"github.com/gotk3/gotk3/glib"
	"github.com/gotk3/gotk3/gtk"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "用法: clipfeed <文本>")
		os.Exit(2)
	}
	gtk.Init(nil)
	disp, err := gdk.DisplayGetDefault()
	if err != nil {
		fmt.Fprintln(os.Stderr, "无显示:", err)
		os.Exit(1)
	}
	cb, err := gtk.ClipboardGetForDisplay(disp, gdk.SELECTION_CLIPBOARD)
	if err != nil {
		fmt.Fprintln(os.Stderr, "取剪贴板失败:", err)
		os.Exit(1)
	}
	cb.SetText(os.Args[1])
	ctx := glib.MainContextDefault()
	end := time.Now().Add(1600 * time.Millisecond)
	for time.Now().Before(end) {
		for ctx.Iteration(false) {
		}
		time.Sleep(5 * time.Millisecond)
	}
	fmt.Fprintln(os.Stderr, "已写入剪贴板:", os.Args[1])
}
