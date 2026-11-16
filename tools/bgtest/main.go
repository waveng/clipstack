// bgtest：验证“给 widget 起名 + 窗口级 CssProvider 能否命中 #name”，
// 并对比 GtkBox / EventBox / GtkViewport 三者是否真的绘制 CSS 背景。
package main

/*
#cgo pkg-config: gtk+-3.0
#include <gtk/gtk.h>
static void bg_of(unsigned long w, double* r, double* g, double* b) {
	GtkStyleContext* c = gtk_widget_get_style_context((GtkWidget*)w);
	GdkRGBA v = {0, 0, 0, 0};
	gtk_style_context_get_background_color(c, GTK_STATE_FLAG_NORMAL, &v);
	*r = v.red; *g = v.green; *b = v.blue;
}
*/
import "C"

import (
	"fmt"
	"os"

	"github.com/gotk3/gotk3/gdk"
	"github.com/gotk3/gotk3/gtk"
)

func bg(w *gtk.Widget) (float64, float64, float64) {
	var r, g, b C.double
	C.bg_of(C.ulong(w.Native()), &r, &g, &b)
	return float64(r), float64(g), float64(b)
}

func main() {
	gtk.Init(&os.Args)
	win, _ := gtk.WindowNew(gtk.WINDOW_TOPLEVEL)
	win.SetName("root-win")
	box, _ := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 4)
	win.Add(box)

	plain, _ := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 0)
	plain.SetName("probe-box")
	plain.SetSizeRequest(120, 30)
	box.PackStart(plain, false, false, 0)

	eb, _ := gtk.EventBoxNew()
	eb.SetName("probe-eb")
	eb.SetSizeRequest(120, 30)
	box.PackStart(eb, false, false, 0)

	prov, _ := gtk.CssProviderNew()
	css := `
#probe-box { background-color: #ff0000; }
#probe-eb  { background-color: #0000ff; }
`
	if err := prov.LoadFromData(css); err != nil {
		fmt.Println("CSS 解析失败:", err)
		return
	}
	scr, _ := gdk.ScreenGetDefault()
	gtk.AddProviderForScreen(scr, prov, uint(gtk.STYLE_PROVIDER_PRIORITY_APPLICATION))
	win.ShowAll()

	r, g, b := bg(plain.ToWidget())
	fmt.Printf("GtkBox  bg = %.3f %.3f %.3f  (期望 1 0 0)\n", r, g, b)
	r, g, b = bg(eb.ToWidget())
	fmt.Printf("EventBox bg = %.3f %.3f %.3f  (期望 0 0 1)\n", r, g, b)
}
