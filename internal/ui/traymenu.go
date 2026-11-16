// traymenu.go —— 托盘图标的右键菜单（应用自绘，仅作兜底）。
//
// 主路径是 DBusMenu：Cinnamon 的 systray applet 经 xapp-sn-watcher 用
// libdbusmenu-gtk 读取 tray 包导出的 com.canonical.dbusmenu，自己渲染菜单，
// 并在点击时回调 Event("clicked")。只有当宿主没有读取 DBusMenu、转而调用
// SNI 的 ContextMenu(x,y) 时，才走这里弹出原生 GTK 菜单（菜单项与 DBusMenu
// 保持一致：设置… / 重启 / 退出）。
//
// 两个必须处理的 GTK3 陷阱：
//  1. gtk_menu_popup_at_rect 必须提供 trigger event，传 NULL 时 GTK 只打印
//     “no trigger event for menu popup” 而完全不显示菜单；托盘右键经 D-Bus
//     异步到达，本进程没有真实 GdkEvent，故合成一个按钮按下事件。
//  2. 弹出菜单需要 attach 到一个已 realize 的 widget，否则可能拒绝 map，
//     故用屏幕外 1x1 的 WINDOW_POPUP 作为宿主。
package ui

/*
#cgo pkg-config: gtk+-3.0
#include <gtk/gtk.h>
#include <gdk/gdk.h>

// popup_menu_at_xy 在屏幕坐标 (x,y) 处弹出菜单。
// 参数用整型承载指针，避免 Go 侧做 uintptr↔unsafe.Pointer 转换。
static void popup_menu_at_xy(unsigned long m, int x, int y) {
	GdkDisplay* disp = gdk_display_get_default();
	GdkWindow* root = gdk_get_default_root_window();
	GdkRectangle r;
	r.x = x; r.y = y; r.width = 1; r.height = 1;

	GdkEvent* ev = gdk_event_new(GDK_BUTTON_PRESS);
	GdkEventButton* be = (GdkEventButton*)ev;
	be->window = (GdkWindow*)g_object_ref(root);
	be->send_event = TRUE;
	be->time = GDK_CURRENT_TIME;
	be->x = x;
	be->y = y;
	be->x_root = x;
	be->y_root = y;
	be->button = 3; // 右键
	be->state = 0;
	be->device = gdk_seat_get_pointer(gdk_display_get_default_seat(disp));
	g_object_ref(be->device);

	gtk_menu_popup_at_rect(GTK_MENU(m), root, &r,
	                       GDK_GRAVITY_SOUTH_WEST, GDK_GRAVITY_NORTH_WEST, ev);
	gdk_event_free(ev);
}

static void attach_menu(unsigned long m, unsigned long w) {
	gtk_menu_attach_to_widget(GTK_MENU(m), GTK_WIDGET(w), NULL);
}
*/
import "C"

import (
	"github.com/gotk3/gotk3/gtk"
)

// TrayMenuCallbacks 托盘右键菜单的动作。
type TrayMenuCallbacks struct {
	OpenPanel func() // 打开历史面板
	Settings  func() // 打开设置窗口
	Clear     func() // 清空历史记录
	Restart   func() // 重启应用
	Quit      func() // 退出应用
}

// menuHost 弹出菜单的宿主窗口（屏幕外 1x1，仅用于让菜单可被 attach）。
var menuHost *gtk.Window

// trayMenuHost 返回（惰性创建的）菜单宿主窗口。
func trayMenuHost() *gtk.Window {
	if menuHost != nil {
		return menuHost
	}
	w, err := gtk.WindowNew(gtk.WINDOW_POPUP)
	if err != nil {
		return nil
	}
	w.SetDefaultSize(1, 1)
	w.Move(-100, -100)
	w.ShowAll() // realize
	menuHost = w
	return menuHost
}

// ShowTrayMenu 在屏幕坐标 (x, y)（托盘图标处）弹出托盘右键菜单。
// 菜单关闭（selection-done）后自动销毁，避免重复点击累积窗口。
func ShowTrayMenu(x, y int, cb TrayMenuCallbacks) {
	m, err := gtk.MenuNew()
	if err != nil {
		return
	}

	add := func(label string, fn func()) {
		mi, err := gtk.MenuItemNewWithLabel(label)
		if err != nil {
			return
		}
		if fn != nil {
			mi.Connect("activate", func() {
				m.Popdown()
				fn()
			})
		}
		m.Append(mi)
	}

	// 与 DBusMenu 保持完全一致的可见项：设置 / 重启 / 清除 / 退出。
	add("设置…", cb.Settings)
	add("重启", cb.Restart)
	add("清除", cb.Clear)
	m.Append(mustSeparator())
	add("退出 clipstack", cb.Quit)

	m.ShowAll()
	m.Connect("selection-done", func() { m.Destroy() })

	if host := trayMenuHost(); host != nil {
		C.attach_menu(C.ulong(m.Native()), C.ulong(host.Native()))
	}
	C.popup_menu_at_xy(C.ulong(m.Native()), C.int(x), C.int(y))
}

// mustSeparator 创建分隔线；失败时返回一个空菜单项占位（几乎不会发生）。
func mustSeparator() gtk.IMenuItem {
	sep, err := gtk.SeparatorMenuItemNew()
	if err != nil {
		mi, _ := gtk.MenuItemNew()
		return mi
	}
	return sep
}
