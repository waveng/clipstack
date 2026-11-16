// Package x11 通过 CGO 薄封装 libX11 / libXtst，提供本工具需要的
// 四项底层能力（GTK 不提供这些能力，或通过 DBus 过于笨重）：
//
//  1. XGrabKey      —— 注册全局快捷键（如 Super+V），系统范围内抢占按键
//  2. XNextEvent    —— 阻塞等待被拦截的按键事件（空闲时零 CPU）
//  3. XTestFakeKeyEvent —— 模拟按下 Ctrl+V，把所选内容粘贴到焦点窗口
//  4. XQueryPointer —— 查询鼠标全局坐标，用于面板跟随弹出
//
// 本包持有独立的 X Display 连接，与 GTK 自己的连接互不干扰：
// 快捷键按键事件只送达本连接，避免与 GTK 事件循环搅在一起。
//
// 说明：XGrabKey 的 modifiers 匹配是“精确匹配”，因此对 CapsLock /
// NumLock / ScrollLock 的开启状态分别附加抓取（8 种组合），
// 保证锁定键开启时快捷键依旧生效。
package x11

/*
#cgo pkg-config: x11 xtst

#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include <X11/Xlib.h>
#include <X11/keysym.h>
#include <X11/extensions/XTest.h>

// silent_error 吞掉 XGrabKey 冲突（BadAccess）等异步错误，
// 让“快捷键被其他程序占用”不至于崩溃整个进程。
static int silent_error(Display *d, XErrorEvent *e) { return 0; }

// grab_errors 统计 XGrabKey 产生的 BadAccess 次数。
// 注意：XGrabKey 的返回值恒为 1（不是 GrabSuccess=0），
// 因此“是否抢到键”只能通过异步错误计数来判断。
static int grab_errors = 0;

static int counting_error(Display *d, XErrorEvent *e) {
	if (e->error_code == BadAccess) grab_errors++;
	return 0;
}

static Display* x11_open(void) { return XOpenDisplay(NULL); }

static void x11_close(Display* d) { XCloseDisplay(d); }

static unsigned int x11_keycode(Display* d, unsigned long keysym) {
	return XKeysymToKeycode(d, (KeySym)keysym);
}

// x11_grab 组合锁定键的全部变体抓取，返回成功抓取的变体个数（0 表示键被占用）。
static int x11_grab(Display* d, unsigned int keycode, unsigned int mods) {
	Window root = DefaultRootWindow(d);
	unsigned int variants[8] = {
		0,
		LockMask,                                    // CapsLock
		Mod2Mask,                                    // NumLock
		Mod5Mask,                                    // ScrollLock
		LockMask | Mod2Mask,
		LockMask | Mod5Mask,
		Mod2Mask | Mod5Mask,
		LockMask | Mod2Mask | Mod5Mask,
	};
	XErrorHandler old = XSetErrorHandler(counting_error);
	grab_errors = 0;
	for (int i = 0; i < 8; i++) {
		XGrabKey(d, keycode, mods | variants[i], root, False,
		         GrabModeAsync, GrabModeAsync);
	}
	XSync(d, False); // 让错误处理器把 BadAccess 全部计入
	int failed = grab_errors;
	XSetErrorHandler(old);
	return 8 - failed;
}

static void x11_ungrab(Display* d, unsigned int keycode, unsigned int mods) {
	Window root = DefaultRootWindow(d);
	unsigned int variants[8] = {
		0,
		LockMask, Mod2Mask, Mod5Mask,
		LockMask | Mod2Mask, LockMask | Mod5Mask,
		Mod2Mask | Mod5Mask, LockMask | Mod2Mask | Mod5Mask,
	};
	XErrorHandler old = XSetErrorHandler(silent_error);
	for (int i = 0; i < 8; i++) {
		XUngrabKey(d, keycode, mods | variants[i], root);
	}
	XSync(d, False);
	XSetErrorHandler(old);
}

// x11_nav_keycodes 把面板导航按键的 keysym 折算为 keycode。
static int x11_nav_keycodes(Display* d, KeyCode* out, int max) {
	static const char* names[] = {"Up", "Down", "Return", "KP_Enter",
	                              "Escape", "Prior", "Next"};
	int n = 0;
	for (int i = 0; i < (int)(sizeof(names) / sizeof(names[0])) && n < max; i++) {
		KeyCode kc = XKeysymToKeycode(d, XStringToKeysym(names[i]));
		if (kc) out[n++] = kc;
	}
	return n;
}

// x11_grab_nav 被动抓取面板导航按键（↑ ↓ Enter Esc PageUp PageDown，含修饰键组合）。
//
// 与“抢占整个键盘”（XGrabKeyboard）不同，被动抓取只在这些键被按下时才把事件
// 送给本连接，因此：输入法等程序持有活动键盘抓取时依然生效，也不会吞掉用户
// 在别处的正常输入。返回成功抓到的键数（0 表示全部被其他程序占用）。
// failed_mask 按位标记抓取失败的按键（bit i 对应 x11_nav_keycodes 的第 i 项）。
static int x11_grab_nav(Display* d, unsigned int* failed_mask) {
	KeyCode kc[8];
	int n = x11_nav_keycodes(d, kc, 8);
	*failed_mask = 0;
	if (n == 0) return 0;
	Window root = DefaultRootWindow(d);
	XErrorHandler old = XSetErrorHandler(counting_error);
	// 锁定键变体：AnyModifier 全量抓取失败时退化为逐组合抓取
	// （输入法常只抓“无修饰”的 Esc/方向键，逐组合仍可能抢到一部分）。
	unsigned int variants[8] = {0, LockMask, Mod2Mask, Mod5Mask,
	                            LockMask | Mod2Mask, LockMask | Mod5Mask,
	                            Mod2Mask | Mod5Mask,
	                            LockMask | Mod2Mask | Mod5Mask};
	int ok = 0;
	for (int i = 0; i < n; i++) {
		grab_errors = 0;
		XGrabKey(d, kc[i], AnyModifier, root, False,
		         GrabModeAsync, GrabModeAsync);
		XSync(d, False); // 逐键同步，才能把 BadAccess 归属到具体按键
		if (grab_errors == 0) {
			ok++;
			continue;
		}
		int got = 0;
		for (int v = 0; v < 8; v++) {
			grab_errors = 0;
			XGrabKey(d, kc[i], variants[v], root, False,
			         GrabModeAsync, GrabModeAsync);
			XSync(d, False);
			if (grab_errors == 0) got++;
		}
		if (got > 0) {
			ok++;
		} else {
			*failed_mask |= (1u << i);
		}
	}
	XSetErrorHandler(old);
	return ok;
}

// x11_ungrab_nav 释放面板导航按键抓取。
static void x11_ungrab_nav(Display* d) {
	KeyCode kc[8];
	int n = x11_nav_keycodes(d, kc, 8);
	Window root = DefaultRootWindow(d);
	XErrorHandler old = XSetErrorHandler(silent_error);
	for (int i = 0; i < n; i++) {
		XUngrabKey(d, kc[i], AnyModifier, root);
		// 逐组合抓取的残留也一并释放（AnyModifier 释放不到它们）
		XUngrabKey(d, kc[i], 0, root);
		XUngrabKey(d, kc[i], LockMask, root);
		XUngrabKey(d, kc[i], Mod2Mask, root);
		XUngrabKey(d, kc[i], Mod5Mask, root);
		XUngrabKey(d, kc[i], LockMask | Mod2Mask, root);
		XUngrabKey(d, kc[i], LockMask | Mod5Mask, root);
		XUngrabKey(d, kc[i], Mod2Mask | Mod5Mask, root);
		XUngrabKey(d, kc[i], LockMask | Mod2Mask | Mod5Mask, root);
	}
	XSync(d, False);
	XSetErrorHandler(old);
}

typedef struct {
	int kind; // 1 = KeyPress, 2 = KeyRelease, 3 = ButtonPress
	unsigned int keycode;
	unsigned int state;
	int x, y; // 根窗口坐标（仅 ButtonPress 有效）
	int button;
} x11_key_event;

// x11_next_key 阻塞等待下一个 KeyPress/KeyRelease/ButtonPress，其余事件丢弃。
static int x11_next_key(Display* d, x11_key_event* out) {
	for (;;) {
		XEvent ev;
		XNextEvent(d, &ev);
		if (ev.type == KeyPress || ev.type == KeyRelease) {
			out->kind    = (ev.type == KeyPress) ? 1 : 2;
			out->keycode = ev.xkey.keycode;
			out->state   = ev.xkey.state;
			return 1;
		}
		if (ev.type == ButtonPress) {
			out->kind   = 3;
			out->x      = ev.xbutton.x_root;
			out->y      = ev.xbutton.y_root;
			out->button = ev.xbutton.button;
			return 1;
		}
	}
}

// x11_select_root_button 订阅/取消订阅根窗口的鼠标按下事件。
// 用于“点击面板外部时自动隐藏”：桌面区域（根窗口）的点击能即时到达，
// 不必依赖轮询，快速点击也不会漏掉。
static void x11_select_root_button(Display* d, int on) {
	XSelectInput(d, DefaultRootWindow(d), on ? ButtonPressMask : 0);
	XFlush(d);
}

// x11_fake_ctrl_v 依次模拟 Ctrl↓ V↓ V↑ Ctrl↑。
// 目标应用随后向本进程的 CLIPBOARD selection 请求数据，由 GTK 主循环应答。
static void x11_fake_ctrl_v(Display* d) {
	KeyCode ctrl = XKeysymToKeycode(d, XK_Control_L);
	KeyCode v    = XKeysymToKeycode(d, XK_v);
	if (ctrl == 0 || v == 0) return;
	XTestFakeKeyEvent(d, ctrl, True,  0);
	XTestFakeKeyEvent(d, v,    True,  0);
	XTestFakeKeyEvent(d, v,    False, 0);
	XTestFakeKeyEvent(d, ctrl, False, 0);
	XFlush(d);
}

// x11_fake_key 模拟单个按键的按下/抬起（自动化验证工具使用）。
static void x11_fake_key(Display* d, unsigned int keycode, int press) {
	if (keycode == 0) return;
	XTestFakeKeyEvent(d, (KeyCode)keycode, press, 0);
	XFlush(d);
}

// x11_click_hold 模拟按下-保持-抬起，hold_ms 控制按住时长。
// 托盘菜单对“按下→抬起”的间隔敏感，过短会让宿主菜单一闪而过。
static void x11_click_hold(Display* d, int x, int y, int button, int hold_ms) {
	XTestFakeMotionEvent(d, -1, x, y, 0);
	XSync(d, False);
	XTestFakeButtonEvent(d, (unsigned int)button, True, 0);
	XFlush(d);
	usleep(hold_ms * 1000);
	XTestFakeButtonEvent(d, (unsigned int)button, False, 0);
	XFlush(d);
}

// x11_click 把指针移到 (x,y) 并模拟一次点击（自动化验证工具使用）。
static void x11_click(Display* d, int x, int y, int button) {
	x11_click_hold(d, x, y, button, 30);
}

// x11_move 只移动指针（自动化验证：触发托盘悬浮提示）。
static void x11_move(Display* d, int x, int y) {
	XTestFakeMotionEvent(d, -1, x, y, 0);
	XFlush(d);
}

static void x11_query_pointer(Display* d, int* x, int* y) {
	Window root = DefaultRootWindow(d);
	Window rret, cret;
	int rx, ry, wx, wy;
	unsigned int mask;
	if (XQueryPointer(d, root, &rret, &cret, &rx, &ry, &wx, &wy, &mask)) {
		*x = rx; *y = ry;
	} else {
		*x = 0; *y = 0;
	}
}

// x11_pointer_state 返回指针坐标与按键掩码（Button1Mask 等）。
static unsigned int x11_pointer_state(Display* d, int* x, int* y) {
	Window root = DefaultRootWindow(d);
	Window rret, cret;
	int rx, ry, wx, wy;
	unsigned int mask = 0;
	if (XQueryPointer(d, root, &rret, &cret, &rx, &ry, &wx, &wy, &mask)) {
		*x = rx; *y = ry;
	} else {
		*x = 0; *y = 0;
	}
	return mask;
}

static void x11_screen_size(Display* d, int* w, int* h) {
	*w = DisplayWidth(d, DefaultScreen(d));
	*h = DisplayHeight(d, DefaultScreen(d));
}

// x11_focused_window 返回当前持有键盘焦点的窗口（None 返回 0）。
static void x11_focused_window(Display* d, unsigned long* out) {
	Window w = None;
	int revert;
	XGetInputFocus(d, &w, &revert);
	*out = (unsigned long)w;
}

// x11_set_focus 把键盘焦点交给指定窗口。
static void x11_set_focus(Display* d, unsigned long w) {
	if (w == None) return;
	XSetInputFocus(d, (Window)w, RevertToPointerRoot, CurrentTime);
	XFlush(d);
}

// x11_raise 把窗口提到堆叠顺序最前。
static void x11_raise(Display* d, unsigned long w) {
	if (w == None) return;
	XRaiseWindow(d, (Window)w);
	XFlush(d);
}

// x11_activate_window 以 EWMH 标准方式请求 WM 激活（置顶+赋焦）窗口。
// 比直接 XSetInputFocus 更可靠：WM 不会回抢，且同步更新
// _NET_ACTIVE_WINDOW，任务栏/焦点状态保持一致。
static void x11_activate_window(Display* d, unsigned long w) {
	if (w == None) return;
	Atom natom = XInternAtom(d, "_NET_ACTIVE_WINDOW", False);
	XClientMessageEvent ev;
	memset(&ev, 0, sizeof(ev));
	ev.type = ClientMessage;
	ev.window = (Window)w;
	ev.message_type = natom;
	ev.format = 32;
	ev.data.l[0] = 1;          // source indication: application
	ev.data.l[1] = CurrentTime;
	ev.data.l[2] = None;       // requestor's currently active window
	ev.data.l[3] = 0;
	ev.data.l[4] = 0;
	XSendEvent(d, DefaultRootWindow(d), False,
	           SubstructureRedirectMask | SubstructureNotifyMask, (XEvent*)&ev);
	XFlush(d);
}

// x11_grab_keyboard 抢占整个键盘：期间所有按键事件只送达本连接，
// 不依赖窗口焦点（弹出面板的标准做法，同 rofi/dmenu）。
// 返回 0 表示成功（GrabSuccess）。
static int x11_grab_keyboard(Display* d) {
	int r = XGrabKeyboard(d, DefaultRootWindow(d), True,
	                      GrabModeAsync, GrabModeAsync, CurrentTime);
	XFlush(d);
	return r;
}

static void x11_ungrab_keyboard(Display* d) {
	XUngrabKeyboard(d, CurrentTime);
	XFlush(d);
}

// x11_window_pid 读窗口的 _NET_WM_PID（GTK 应用都会设置；失败为 0）。
static unsigned long x11_window_pid(Display* d, Window w) {
	Atom netwm = XInternAtom(d, "_NET_WM_PID", False);
	Atom actual;
	int fmt;
	unsigned long len, left;
	unsigned char* prop = NULL;
	unsigned long pid = 0;
	if (XGetWindowProperty(d, w, netwm, 0, 4, False, AnyPropertyType,
	                       &actual, &fmt, &len, &left, &prop) == Success && prop != NULL) {
		if (fmt == 32 && len >= 1) {
			pid = *(unsigned long*)prop;
		}
		XFree(prop);
	}
	return pid;
}

// x11_find_window_under 在以 root 为根的窗口树中递归查找 _NET_WM_NAME
// 与 needle 完全一致、且 _NET_WM_PID 等于 pid 的窗口。
// 同时匹配标题与进程 ID：桌面上可能存在同名标题的其他窗口
// （例如用户用 Nemo 打开了名为 clipstack 的文件夹）。
static unsigned long x11_find_window_under(Display* d, Window root, const char* needle, size_t nlen, unsigned long pid, int depth) {
	Window rret, pretp, *children = NULL;
	unsigned int n = 0;
	unsigned long found = 0;
	Atom netwm = XInternAtom(d, "_NET_WM_NAME", False);
	if (!XQueryTree(d, root, &rret, &pretp, &children, &n)) return 0;
	for (unsigned int i = 0; i < n && !found; i++) {
		Atom actual;
		int fmt;
		unsigned long len, left;
		unsigned char* prop = NULL;
		if (XGetWindowProperty(d, children[i], netwm, 0, 512, False,
		                       AnyPropertyType, &actual, &fmt,
		                       &len, &left, &prop) == Success && prop != NULL) {
			if (fmt == 8 && len == nlen && memcmp(prop, needle, nlen) == 0
			    && x11_window_pid(d, children[i]) == pid) {
				found = (unsigned long)children[i];
			}
			XFree(prop);
		}
		if (!found && depth > 0) {
			found = x11_find_window_under(d, children[i], needle, nlen, pid, depth - 1);
		}
	}
	if (children) XFree(children);
	return found;
}

// x11_find_toplevel 从根窗口开始递归查找本进程的指定标题窗口。
static unsigned long x11_find_toplevel(Display* d, const char* needle, size_t nlen, unsigned long pid, int depth) {
	return x11_find_window_under(d, DefaultRootWindow(d), needle, nlen, pid, depth);
}

// x11_init_threads 开启 Xlib 线程安全（必须先于其他 Xlib 调用）。
// 本连接同时被主线程（模拟按键/查询鼠标）与事件 goroutine 使用。
static void x11_init_threads(void) { XInitThreads(); }
*/
import "C"

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"unsafe"
)

// X11 修饰键位掩码（X.h 定义，这里用 Go 常量复述，避免暴露 C 类型）。
const (
	ModShift   = 1 << 0 // Shift
	ModControl = 1 << 2 // Ctrl
	ModAlt     = 1 << 3 // Mod1 / Alt
	ModSuper   = 1 << 6 // Mod4 / Super（Windows 徽标键）
)

// modCareMask 是判断快捷键命中时关心的修饰键位。
const modCareMask = ModShift | ModControl | ModAlt | ModSuper

// Conn 是一条独立的 X 服务器连接。
type Conn struct {
	d *C.Display
}

// InitThreads 必须在**本进程第一次调用 Xlib 之前**执行（app.Run 里要排在
// gtk.Init 前面）。
//
// XInitThreads() 只在“进程内还没打开过任何 display”时生效，之后再调是空转
// （返回 0、锁不会装上）。而 GDK 在 gtk.Init 里就打开了自己的 display ——
// 早期实现把这一步放在 Open() 里（gtk.Init 之后），等于没做：本程序有一条
// X11 事件循环 goroutine 与 GTK 主线程共用同一个 Display（抓导航键、查鼠标
// 位置），两条线程同时进 Xlib 就会随机撞上
//
//	xcb_io.c:257: poll_for_event: 假设 'dpy->xcb->event_owner == XlibOwnsEventQueue
//	&& !dpy->xcb->event_waiter' 失败
//
// 然后直接 SIGABRT（实测在唤出面板抓导航键的瞬间偶发崩溃）。
func InitThreads() { C.x11_init_threads() }

// Open 连接 $DISPLAY 指示的 X 服务器。
func Open() (*Conn, error) {
	C.x11_init_threads() // 再调一次是无害的幂等兜底（见 InitThreads 的说明）
	d := C.x11_open()
	if d == nil {
		return nil, errors.New("无法打开 X11 显示（请在 X11 会话中运行；纯 Wayland 会话不受支持）")
	}
	return &Conn{d: d}, nil
}

// Close 释放连接。
func (c *Conn) Close() {
	if c != nil && c.d != nil {
		C.x11_close(c.d)
		c.d = nil
	}
}

// Keycode 返回 keysym 对应的物理键码（用于 XGrabKey）。
func (c *Conn) Keycode(keysym uint) uint {
	return uint(C.x11_keycode(c.d, C.ulong(keysym)))
}

// GrabHotkey 抓取 (keycode, mods) 组合。返回成功的变体个数，0 表示整体失败
// （典型原因是快捷键被其他程序抢占）。
func (c *Conn) GrabHotkey(keycode, mods uint) int {
	return int(C.x11_grab(c.d, C.uint(keycode), C.uint(mods)))
}

// UngrabHotkey 解除抓取。
func (c *Conn) UngrabHotkey(keycode, mods uint) {
	C.x11_ungrab(c.d, C.uint(keycode), C.uint(mods))
}

// NextKey 阻塞等待下一个按键事件。仅用于独立 goroutine：
// CGO 调用阻塞时 Go 运行时会挂起当前 M，其余 goroutine 照常调度，
// 空闲时不消耗任何 CPU（事件驱动，无轮询）。
func (c *Conn) NextKey() Event {
	ev := (*C.x11_key_event)(C.malloc(C.sizeof_x11_key_event))
	defer C.free(unsafe.Pointer(ev))
	if C.x11_next_key(c.d, ev) != 1 {
		return Event{}
	}
	return Event{
		Kind:    int(ev.kind),
		Keycode: uint(ev.keycode),
		State:   uint(ev.state),
		X:       int(ev.x),
		Y:       int(ev.y),
		Button:  int(ev.button),
	}
}

// SelectRootButtonPress 订阅/取消订阅根窗口鼠标按下事件。
func (c *Conn) SelectRootButtonPress(on bool) {
	o := 0
	if on {
		o = 1
	}
	C.x11_select_root_button(c.d, C.int(o))
}

// FakeCtrlV 在当前焦点窗口模拟按下并松开 Ctrl+V。
func (c *Conn) FakeCtrlV() {
	C.x11_fake_ctrl_v(c.d)
}

// FakeKey 模拟单个物理键的按下/抬起（自动化验证使用）。
func (c *Conn) FakeKey(keycode uint, press bool) {
	p := 0
	if press {
		p = 1
	}
	C.x11_fake_key(c.d, C.uint(keycode), C.int(p))
}

// Click 把指针移到 (x,y) 并模拟一次鼠标点击（自动化验证使用）。
// button: 1=左键, 2=中键, 3=右键。
func (c *Conn) Click(x, y, button int) {
	C.x11_click(c.d, C.int(x), C.int(y), C.int(button))
}

// MoveTo 只移动指针不做点击（自动化验证：用于触发托盘悬浮提示）。
func (c *Conn) MoveTo(x, y int) {
	C.x11_move(c.d, C.int(x), C.int(y))
}

// ClickHold 与 Click 相同，但按住 holdMs 毫秒再抬起（托盘菜单调试用）。
func (c *Conn) ClickHold(x, y, button, holdMs int) {
	C.x11_click_hold(c.d, C.int(x), C.int(y), C.int(button), C.int(holdMs))
}

// 事件类型（NextKey 返回值中的 Kind 字段）。
const (
	EvKeyPress    = 1
	EvKeyRelease  = 2
	EvButtonPress = 3
)

// Event 是本连接上读到的事件：按键或根窗口上的鼠标按下。
type Event struct {
	Kind    int  // EvKeyPress / EvKeyRelease / EvButtonPress
	Keycode uint // 按键码（按键事件）
	State   uint // 修饰键状态（按键事件）
	X, Y    int  // 根窗口坐标（鼠标事件）
	Button  int  // 1=左 2=中 3=右（鼠标事件）
}

// 常用 keysym（X11/keysymdef.h），供验证工具组合模拟按键。
const (
	KeysymSuperL  = 0xffeb // Super 左
	KeysymCtrlL   = 0xffe3 // Ctrl 左
	KeysymEsc     = 0xff1b // Escape
	KeysymReturn  = 0xff0d // Enter
	KeysymUp      = 0xff52 // ↑
	KeysymDown    = 0xff54 // ↓（标准 XK_Down；0xff53 是 →，写反会导致 ↓ 无响应）
	KeysymKPEnter = 0xff8d // 小键盘 Enter
)

// QueryPointer 返回鼠标在根窗口坐标系中的位置。
func (c *Conn) QueryPointer() (x, y int) {
	var cx, cy C.int
	C.x11_query_pointer(c.d, &cx, &cy)
	return int(cx), int(cy)
}

// PointerState 返回指针坐标与按键掩码（Button1Mask=1<<8 等）。
// 面板可见时用于检测“点击面板外部”从而自动隐藏。
func (c *Conn) PointerState() (x, y int, mask uint) {
	var cx, cy C.int
	m := C.x11_pointer_state(c.d, &cx, &cy)
	return int(cx), int(cy), uint(m)
}

// GrabNavKeys 被动抓取面板导航键（↑ ↓ Enter Esc PageUp/PageDown）。
// 返回成功抓到的键数；0 表示这些键全被其他程序占用。
// 与 GrabKeyboard（抢占整个键盘）相比，它不依赖窗口焦点，也不会被
// 输入法持有的活动键盘抓取挡住——这是面板导航可靠性最关键的一环。
func (c *Conn) GrabNavKeys() (ok int, failedMask uint) {
	var mask C.uint
	n := C.x11_grab_nav(c.d, &mask)
	return int(n), uint(mask)
}

// NavKeyNames 与 x11_nav_keycodes 顺序一致的按键名（日志/诊断用）。
var NavKeyNames = []string{"Up", "Down", "Return", "KP_Enter", "Escape", "Prior", "Next"}

// UngrabNavKeys 释放导航键抓取。
func (c *Conn) UngrabNavKeys() {
	C.x11_ungrab_nav(c.d)
}

// FocusedWindow 返回当前持有键盘焦点的窗口 ID（0 表示无）。
// 粘贴时序用：面板弹出前记录目标窗口，模拟 Ctrl+V 前等待焦点归还。
func (c *Conn) FocusedWindow() uint64 {
	var w C.ulong
	C.x11_focused_window(c.d, &w)
	return uint64(w)
}

// SetInputFocus 把键盘焦点交给指定窗口。
func (c *Conn) SetInputFocus(win uint64) {
	C.x11_set_focus(c.d, C.ulong(win))
}

// RaiseWindow 把指定窗口提到堆叠最前。
func (c *Conn) RaiseWindow(win uint64) {
	C.x11_raise(c.d, C.ulong(win))
}

// FindToplevelByTitle 按 _NET_WM_NAME + 本进程 PID 精确匹配查找窗口
// （找不到为 0）。递归 4 层以覆盖 WM frame 下的被重挂窗口。
func (c *Conn) FindToplevelByTitle(title string) uint64 {
	cstr := C.CString(title)
	defer C.free(unsafe.Pointer(cstr))
	return uint64(C.x11_find_toplevel(c.d, cstr, C.size_t(len(title)),
		C.ulong(os.Getpid()), 4))
}

// ActivateWindow 以 EWMH 标准方式请求 WM 置顶并聚焦窗口。
func (c *Conn) ActivateWindow(win uint64) {
	C.x11_activate_window(c.d, C.ulong(win))
}

// GrabKeyboard 抢占键盘：成功后所有按键事件经 NextKey 送达本连接。
func (c *Conn) GrabKeyboard() bool {
	return int(C.x11_grab_keyboard(c.d)) == 0 // GrabSuccess == 0
}

// UngrabKeyboard 释放键盘抓取。
func (c *Conn) UngrabKeyboard() {
	C.x11_ungrab_keyboard(c.d)
}

// ScreenSize 返回默认屏幕尺寸（像素）。
func (c *Conn) ScreenSize() (w, h int) {
	var cw, ch C.int
	C.x11_screen_size(c.d, &cw, &ch)
	return int(cw), int(ch)
}

// ---------------------------------------------------------------------------
// 快捷键字符串解析："Super+v" / "Ctrl+Alt+V" / "Shift+Insert" ...
// ---------------------------------------------------------------------------

// ParseHotkey 把形如 "Super+v" 的描述解析为 (modifier 掩码, keysym)。
// 修饰符不区分大小写，分隔符支持 '+' 与 '-'。
func ParseHotkey(s string) (mods uint, keysym uint, err error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, 0, errors.New("快捷键为空")
	}
	sep := "+"
	if !strings.Contains(s, "+") && strings.Contains(s, "-") {
		sep = "-"
	}
	parts := strings.Split(s, sep)
	var key string
	for i, p := range parts {
		p = strings.TrimSpace(strings.ToLower(p))
		last := i == len(parts)-1
		switch p {
		case "":
			return 0, 0, fmt.Errorf("快捷键含空段: %q", s)
		case "ctrl", "control":
			mods |= ModControl
		case "shift":
			mods |= ModShift
		case "alt", "option":
			mods |= ModAlt
		case "super", "win", "windows", "meta", "cmd", "command":
			mods |= ModSuper
		default:
			if !last {
				return 0, 0, fmt.Errorf("无法识别的修饰键 %q（支持 ctrl/shift/alt/super/meta）", p)
			}
			key = p
		}
	}
	if key == "" {
		return 0, 0, fmt.Errorf("快捷键缺少主键: %q", s)
	}
	keysym, err = keysymFor(key)
	if err != nil {
		return 0, 0, err
	}
	return mods, keysym, nil
}

// keysymFor 计算键名的 keysym。数值取自 X11/keysymdef.h。
func keysymFor(key string) (uint, error) {
	if len(key) == 1 {
		c := key[0]
		if c >= 0x20 && c <= 0x7e { // 可打印 ASCII 单字符
			return uint(c), nil
		}
		return 0, fmt.Errorf("不支持的按键 %q", key)
	}
	switch key {
	case "esc", "escape":
		return 0xff1b, nil
	case "tab":
		return 0xff09, nil
	case "enter", "return":
		return 0xff0d, nil
	case "space":
		return 0x20, nil
	case "insert", "ins":
		return 0xff63, nil
	case "delete", "del":
		return 0xffff, nil
	case "home":
		return 0xff50, nil
	case "end":
		return 0xff57, nil
	case "pageup":
		return 0xff55, nil
	case "pagedown":
		return 0xff56, nil
	case "print":
		return 0xff61, nil
	}
	if len(key) == 2 || len(key) == 3 {
		if key[0] == 'f' || key[0] == 'F' {
			n, err := strconv.Atoi(key[1:])
			if err == nil && n >= 1 && n <= 12 {
				return 0xffbe + uint(n) - 1, nil
			}
		}
	}
	return 0, fmt.Errorf("不支持的按键 %q（可用：单字符、F1-F12、esc/tab/enter/space/insert 等）", key)
}

// ModsMatch 判断事件 state 是否精确命中快捷键的修饰键组合
// （忽略 CapsLock / NumLock 等锁定键位）。
func ModsMatch(state, mods uint) bool {
	return state&modCareMask == mods&modCareMask
}
