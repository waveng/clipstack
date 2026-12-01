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
#include <poll.h>
#include <errno.h>
#include <fcntl.h>
#include <X11/Xlib.h>
#include <X11/keysym.h>
#include <X11/extensions/XTest.h>

// ---------------------------------------------------------------------------
// Xlib 并发约束（clipstack v0.0.3 修复「偶发崩溃退出」的核心）
//
// libX11 1.8.x 的 src/xcb_io.c:257 poll_for_event() 有一条硬断言：
//     assert(dpy->xcb->event_owner == XlibOwnsEventQueue && !dpy->xcb->event_waiter);
// 也就是说，同一条 Display 连接上，只要有一个线程阻塞在 XNextEvent()
// （event_waiter=1），另一个线程再调用任何「等回复」的 Xlib 函数
// （XSync / XQueryPointer / XGetInputFocus / XQueryTree ...）就可能直接
// SIGABRT。XInitThreads() 只保证锁的线程安全，并不能解除这条约束。
//
// 本包的做法：
//   1) 所有 Xlib 调用由 Go 侧一把互斥锁串行化（见 Conn.mu）；
//   2) 事件循环不再阻塞在 Xlib 内部的 XNextEvent，而是先 XPending()
//      确认队列非空再取事件，队列空时在「连接 fd + 唤醒管道」上 poll(-1)。
//      这样任何线程都不会成为 event_waiter，空闲时依然是 0 CPU、无轮询。
//   3) 唤醒管道让控制线程在改完 X 状态后能立刻把事件循环叫醒。
// ---------------------------------------------------------------------------

typedef struct {
	int kind; // 1 = KeyPress, 2 = KeyRelease, 3 = ButtonPress
	unsigned int keycode;
	unsigned int state;
	int x, y; // 根窗口坐标（仅 ButtonPress 有效）
	int button;
} x11_key_event;

// 窗口在遍历过程中被别的程序销毁是常态（浏览器/终端频繁开关窗口），
// 这类异步 BadWindow/BadMatch 若交给 GDK 的默认错误处理器会直接 exit(1)，
// 表现为「用着用着程序就不见了」。这里统一吞掉并链式保留 GDK 的处理器。
static XErrorHandler cs_prev_error_handler = NULL;

static int cs_tolerant_error(Display *d, XErrorEvent *e) {
	if (e->error_code == BadWindow || e->error_code == BadMatch ||
	    e->error_code == BadDrawable) {
		return 0;
	}
	if (cs_prev_error_handler) {
		return cs_prev_error_handler(d, e);
	}
	return 0;
}

static void cs_install_error_handler(void) {
	cs_prev_error_handler = XSetErrorHandler(cs_tolerant_error);
}

static int cs_wake_pipe[2] = {-1, -1};

static void cs_wake_init(void) {
	if (cs_wake_pipe[0] >= 0) return;
	if (pipe(cs_wake_pipe) == 0) {
		// 两端都要非阻塞：读端若保持阻塞，排空管道时的最后一次
		// read() 会永久卡住事件循环（本次调试中实际踩到）。
		for (int i = 0; i < 2; i++) {
			int fl = fcntl(cs_wake_pipe[i], F_GETFL, 0);
			if (fl >= 0) fcntl(cs_wake_pipe[i], F_SETFL, fl | O_NONBLOCK);
		}
	}
}

static void cs_wake_signal(void) {
	if (cs_wake_pipe[1] < 0) return;
	char b = 1;
	ssize_t n = write(cs_wake_pipe[1], &b, 1);
	(void)n;
}

static int cs_conn_fd(Display *d) { return ConnectionNumber(d); }

// cs_wait_xfd 在 X 连接 fd 与唤醒管道上等待（不进 Xlib，不持锁）。
// 1s 兜底超时只是防止 Xlib 内部缓冲了事件却没让 fd 变可读的极端情形，
// 每秒一次系统调用，不是轮询，空闲 CPU 仍为 0。
static void cs_wait_xfd(int xfd) {
	struct pollfd fds[2];
	fds[0].fd = xfd;              fds[0].events = POLLIN; fds[0].revents = 0;
	fds[1].fd = cs_wake_pipe[0];  fds[1].events = POLLIN; fds[1].revents = 0;
	int r = poll(fds, 2, 1000);
	(void)r;
	if (cs_wake_pipe[0] >= 0 && (fds[1].revents & POLLIN)) {
		char buf[64];
		while (read(cs_wake_pipe[0], buf, sizeof(buf)) > 0) { }
	}
}

// cs_try_next_event 只有在 XPending > 0 时才调 XNextEvent；
// XNextEvent 因而永远走「从队列弹一个」的路径，不会进入 _XReadEvents
// （那条路径才会设置 event_waiter=1 并阻塞）。
static int cs_try_next_event(Display *d, x11_key_event *out) {
	while (XPending(d) > 0) {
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
	return 0;
}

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
	"sync"
	"sync/atomic"
	"time"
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
//
// mu 保证「同一时刻只有一个线程在 Xlib 里」：事件循环、GTK 主线程的抓取/查询、
// 粘贴 goroutine 的焦点轮询都会碰这条 Display，并发调用会触发 libX11
// xcb_io.c 的 event_owner/event_waiter 断言（SIGABRT），详见 C 段注释。
// 事件循环等待事件时会先释放 mu 再 poll(2) 连接 fd，因此不会死锁，
// 空闲时也没有任何定时器或轮询开销。
type Conn struct {
	d      *C.Display
	mu     sync.Mutex
	closed atomic.Bool
}

// InstallErrorHandler 在 gtk.Init 之后安装「容忍窗口消失」的 X 错误处理器。
// X 的错误处理器是进程全局的：本进程同时有 GDK 的连接和自有连接，
// 查询窗口树时窗口刚好被销毁产生的 BadWindow 若不拦下，GDK 默认处理器
// 会直接 exit(1)，表现为偶发「静默退出」。
func InstallErrorHandler() { C.cs_install_error_handler() }

// InitThreads 必须在**本进程第一次调用 Xlib 之前**执行（app.Run 里要排在
// gtk.Init 前面）。
//
// XInitThreads() 只在“进程内还没打开过任何 display”时生效，之后再调是空转
// （返回 0、锁不会装上）。注意它只提供锁的线程安全，**不能**让
// 「一个线程阻塞在 XNextEvent、另一个线程等回复」变得合法：libX11 1.8.7
// 的 poll_for_event() 仍会断言 !event_waiter 并 SIGABRT。真正的修复是
// Conn.mu + 非阻塞事件循环（见 C 段开头）。
func InitThreads() { C.x11_init_threads() }

// Open 连接 $DISPLAY 指示的 X 服务器。
func Open() (*Conn, error) {
	C.x11_init_threads() // 再调一次是无害的幂等兜底（见 InitThreads 的说明）
	C.cs_wake_init()
	d := C.x11_open()
	if d == nil {
		return nil, errors.New("无法打开 X11 显示（请在 X11 会话中运行；纯 Wayland 会话不受支持）")
	}
	return &Conn{d: d}, nil
}

// wake 叫醒可能在 poll(2) 中等待的事件循环（调用方已释放/即将释放 mu）。
func (c *Conn) wake() { C.cs_wake_signal() }

// Close 释放连接。
func (c *Conn) Close() {
	if c == nil || c.d == nil {
		return
	}
	c.mu.Lock()
	if c.closed.Swap(true) {
		c.mu.Unlock()
		return
	}
	C.x11_close(c.d)
	c.d = nil
	c.mu.Unlock()
	c.wake()
}

// Keycode 返回 keysym 对应的物理键码（用于 XGrabKey）。
func (c *Conn) Keycode(keysym uint) uint {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.wake()
	return uint(C.x11_keycode(c.d, C.ulong(keysym)))
}

// GrabHotkey 抓取 (keycode, mods) 组合。返回成功的变体个数，0 表示整体失败
// （典型原因是快捷键被其他程序抢占）。
func (c *Conn) GrabHotkey(keycode, mods uint) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.wake()
	return int(C.x11_grab(c.d, C.uint(keycode), C.uint(mods)))
}

// UngrabHotkey 解除抓取。
func (c *Conn) UngrabHotkey(keycode, mods uint) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.wake()
	C.x11_ungrab(c.d, C.uint(keycode), C.uint(mods))
}

// NextKey 等待下一个按键/根窗口鼠标事件。仅用于独立 goroutine。
//
// 与旧实现的关键区别：**不再阻塞在 Xlib 内部的 XNextEvent**。那条路径会
// 把本连接标记为 event_waiter=1，此时 GTK 主线程只要再调一次 XSync /
// XQueryPointer 之类的回复型调用，libX11 的 poll_for_event() 断言就会
// SIGABRT（本次「偶发崩溃退出」的根因）。现在改为：
//
//	取锁 → XPending/XNextEvent 弹出已排队事件 → 释放锁 → poll(连接 fd)
//
// 事件循环等待时既不持锁也不进 Xlib，控制线程可以安全地调用任意 Xlib
// 函数；空闲时阻塞在 poll(2) 上，没有定时器与轮询开销。
func (c *Conn) NextKey() Event {
	ev := (*C.x11_key_event)(C.malloc(C.sizeof_x11_key_event))
	defer C.free(unsafe.Pointer(ev))
	for {
		if c.closed.Load() {
			time.Sleep(20 * time.Millisecond) // 退出过程中不要空转
			return Event{}
		}
		c.mu.Lock()
		if c.d == nil {
			c.mu.Unlock()
			return Event{}
		}
		got := C.cs_try_next_event(c.d, ev)
		xfd := C.cs_conn_fd(c.d)
		c.mu.Unlock()
		if got == 1 {
			return Event{
				Kind:    int(ev.kind),
				Keycode: uint(ev.keycode),
				State:   uint(ev.state),
				X:       int(ev.x),
				Y:       int(ev.y),
				Button:  int(ev.button),
			}
		}
		C.cs_wait_xfd(xfd)
	}
}

// SelectRootButtonPress 订阅/取消订阅根窗口鼠标按下事件。
func (c *Conn) SelectRootButtonPress(on bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.wake()
	o := 0
	if on {
		o = 1
	}
	C.x11_select_root_button(c.d, C.int(o))
}

// FakeCtrlV 在当前焦点窗口模拟按下并松开 Ctrl+V。
func (c *Conn) FakeCtrlV() {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.wake()
	C.x11_fake_ctrl_v(c.d)
}

// FakeKey 模拟单个物理键的按下/抬起（自动化验证使用）。
func (c *Conn) FakeKey(keycode uint, press bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.wake()
	p := 0
	if press {
		p = 1
	}
	C.x11_fake_key(c.d, C.uint(keycode), C.int(p))
}

// Click 把指针移到 (x,y) 并模拟一次鼠标点击（自动化验证使用）。
// button: 1=左键, 2=中键, 3=右键。
func (c *Conn) Click(x, y, button int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.wake()
	C.x11_click(c.d, C.int(x), C.int(y), C.int(button))
}

// MoveTo 只移动指针不做点击（自动化验证：用于触发托盘悬浮提示）。
func (c *Conn) MoveTo(x, y int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.wake()
	C.x11_move(c.d, C.int(x), C.int(y))
}

// ClickHold 与 Click 相同，但按住 holdMs 毫秒再抬起（托盘菜单调试用）。
func (c *Conn) ClickHold(x, y, button, holdMs int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.wake()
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
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.wake()
	var cx, cy C.int
	C.x11_query_pointer(c.d, &cx, &cy)
	return int(cx), int(cy)
}

// PointerState 返回指针坐标与按键掩码（Button1Mask=1<<8 等）。
// 面板可见时用于检测“点击面板外部”从而自动隐藏。
func (c *Conn) PointerState() (x, y int, mask uint) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.wake()
	var cx, cy C.int
	m := C.x11_pointer_state(c.d, &cx, &cy)
	return int(cx), int(cy), uint(m)
}

// GrabNavKeys 被动抓取面板导航键（↑ ↓ Enter Esc PageUp/PageDown）。
// 返回成功抓到的键数；0 表示这些键全被其他程序占用。
// 与 GrabKeyboard（抢占整个键盘）相比，它不依赖窗口焦点，也不会被
// 输入法持有的活动键盘抓取挡住——这是面板导航可靠性最关键的一环。
func (c *Conn) GrabNavKeys() (ok int, failedMask uint) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.wake()
	var mask C.uint
	n := C.x11_grab_nav(c.d, &mask)
	return int(n), uint(mask)
}

// NavKeyNames 与 x11_nav_keycodes 顺序一致的按键名（日志/诊断用）。
var NavKeyNames = []string{"Up", "Down", "Return", "KP_Enter", "Escape", "Prior", "Next"}

// UngrabNavKeys 释放导航键抓取。
func (c *Conn) UngrabNavKeys() {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.wake()
	C.x11_ungrab_nav(c.d)
}

// FocusedWindow 返回当前持有键盘焦点的窗口 ID（0 表示无）。
// 粘贴时序用：面板弹出前记录目标窗口，模拟 Ctrl+V 前等待焦点归还。
func (c *Conn) FocusedWindow() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.wake()
	var w C.ulong
	C.x11_focused_window(c.d, &w)
	return uint64(w)
}

// SetInputFocus 把键盘焦点交给指定窗口。
func (c *Conn) SetInputFocus(win uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.wake()
	C.x11_set_focus(c.d, C.ulong(win))
}

// RaiseWindow 把指定窗口提到堆叠最前。
func (c *Conn) RaiseWindow(win uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.wake()
	C.x11_raise(c.d, C.ulong(win))
}

// FindToplevelByTitle 按 _NET_WM_NAME + 本进程 PID 精确匹配查找窗口
// （找不到为 0）。递归 4 层以覆盖 WM frame 下的被重挂窗口。
func (c *Conn) FindToplevelByTitle(title string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.wake()
	cstr := C.CString(title)
	defer C.free(unsafe.Pointer(cstr))
	return uint64(C.x11_find_toplevel(c.d, cstr, C.size_t(len(title)),
		C.ulong(os.Getpid()), 4))
}

// ActivateWindow 以 EWMH 标准方式请求 WM 置顶并聚焦窗口。
func (c *Conn) ActivateWindow(win uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.wake()
	C.x11_activate_window(c.d, C.ulong(win))
}

// GrabKeyboard 抢占键盘：成功后所有按键事件经 NextKey 送达本连接。
func (c *Conn) GrabKeyboard() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.wake()
	return int(C.x11_grab_keyboard(c.d)) == 0 // GrabSuccess == 0
}

// UngrabKeyboard 释放键盘抓取。
func (c *Conn) UngrabKeyboard() {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.wake()
	C.x11_ungrab_keyboard(c.d)
}

// ScreenSize 返回默认屏幕尺寸（像素）。
func (c *Conn) ScreenSize() (w, h int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.wake()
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
