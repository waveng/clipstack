// themetest 验证“运行期再次 ApplyTheme 是否真的换肤”。
// 用 GTK 实际计算出的 background-color 判断，不依赖肉眼。
//
// 用法：themetest   （需要有 X 显示）
package main

/*
#cgo pkg-config: gtk+-3.0
#include <gtk/gtk.h>

static void panel_bg(unsigned long w, double* r, double* g, double* b, double* a) {
	GtkStyleContext* ctx = gtk_widget_get_style_context((GtkWidget*)w);
	GdkRGBA c = {0, 0, 0, 0};
	gtk_style_context_get_background_color(ctx, GTK_STATE_FLAG_NORMAL, &c);
	*r = c.red; *g = c.green; *b = c.blue; *a = c.alpha;
}
*/
import "C"

import (
	"fmt"
	"time"
	"unsafe"

	"github.com/gotk3/gotk3/glib"
	"github.com/gotk3/gotk3/gtk"

	"clipstack/internal/ui"
)

func pump(ms int) {
	ctx := glib.MainContextDefault()
	end := time.Now().Add(time.Duration(ms) * time.Millisecond)
	for time.Now().Before(end) {
		for ctx.Iteration(false) {
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func bg(w *gtk.Window) (float64, float64, float64, float64) {
	var r, g, b, a C.double
	C.panel_bg(C.ulong(w.Native()), &r, &g, &b, &a)
	return float64(r), float64(g), float64(b), float64(a)
}

func main() {
	gtk.Init(nil)
	win, _ := gtk.WindowNew(gtk.WINDOW_POPUP)
	win.SetName("clipstack-panel")
	win.SetDefaultSize(300, 200)
	win.ShowAll()
	pump(60)

	r1, g1, b1, _ := bg(win)
	fmt.Printf("初始（无样式）       bg=(%.3f,%.3f,%.3f)\n", r1, g1, b1)

	ui.ApplyTheme(win, "light")
	pump(60)
	r2, g2, b2, _ := bg(win)
	fmt.Printf("ApplyTheme(light)    bg=(%.3f,%.3f,%.3f)  期望≈(0.969,0.973,0.980)\n", r2, g2, b2)

	ui.ApplyTheme(win, "dark")
	pump(60)
	r3, g3, b3, _ := bg(win)
	fmt.Printf("ApplyTheme(dark)     bg=(%.3f,%.3f,%.3f)  期望≈(0.141,0.157,0.184)\n", r3, g3, b3)

	if r3 > 0.5 {
		fmt.Println("结论：再次 ApplyTheme 未生效（浅色样式仍在生效）")
	} else {
		fmt.Println("结论：再次 ApplyTheme 生效")
	}
	_ = unsafe.Pointer(nil)
}
