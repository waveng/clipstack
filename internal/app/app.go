// Package app 把各模块装配成完整应用：
//
//   - GTK 主循环（主线程）持有剪贴板监听与面板；
//   - 独立 goroutine 阻塞在 X11 按键事件上（空闲零 CPU），
//     按下全局快捷键时通过 glib.IdleAdd 回到主线程弹出面板；
//   - 选择条目后：写回剪贴板 → 隐藏面板 → 延迟模拟 Ctrl+V；
//   - 自身写入剪贴板会触发 owner-change，靠“抑制窗口 + 内容指纹”避免
//     把刚粘贴的内容再次记入历史（无限循环问题）。
package app

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gotk3/gotk3/gdk"
	"github.com/gotk3/gotk3/glib"
	"github.com/gotk3/gotk3/gtk"

	"clipstack/internal/config"
	"clipstack/internal/fileclip"
	filecb "clipstack/internal/fileclip/clipboard"
	"clipstack/internal/store"
	"clipstack/internal/tray"
	"clipstack/internal/ui"
	"clipstack/internal/x11"
)

// captureDelayMs owner-change 到真正读取剪贴板之间的延迟：
// 等 selection 新 owner 把数据准备就绪。
const captureDelayMs = 120

// selfWriteWindow 抑制窗口时长：期间内容与自身写入一致的 owner-change 被忽略。
const selfWriteWindow = 3 * time.Second

// App 持有全部运行时状态。
type App struct {
	cfg  config.Config
	st   *store.Store
	clip *gtk.Clipboard
	x    *x11.Conn

	// 自身写入抑制（只在 GTK 主线程访问，无需加锁）
	selfWriteUntil         time.Time
	selfWriteHash          string
	selfWriteW, selfWriteH int    // 最近一次自身写入的图片尺寸（GTK 重编码会改变字节，需按尺寸兜底）
	selfWriteFiles         string // 最近一次自身写入的文件集合标识（fileclip.Key）

	// 防抖保存（主线程）
	savePending bool

	// 剪贴板捕获的重入保护（主线程）。WaitForText / wait_for_contents
	// 会进入嵌套 GTK 主循环，期间 owner-change 定时器可能再次触发
	// captureClipboard；嵌套读取 selection 是 GTK3 的经典崩溃来源。
	capturing      bool
	capturePending bool

	// 托盘图标（可为 nil：watcher 未就绪时由重试逻辑补齐）
	tray          *tray.Tray
	trayWatchStop func() // 退出时释放 watcher 信号订阅

	// 设置窗口（可为 nil：未打开过）
	settings *ui.SettingsWindow

	// 粘贴目标窗口：面板弹出前持有键盘焦点的窗口，
	// 粘贴时等待 WM 把焦点归还给它后再模拟 Ctrl+V。
	pasteTarget uint64

	// 面板导航键抓取状态（X11 事件 goroutine 与主线程并发访问）
	hotMu        sync.Mutex
	hotKeycode   uint
	hotMods      uint
	panel        *ui.Panel
	panelGrabbed bool

	// 点击外部自动隐藏的监视 goroutine 停止信号
	outMu       sync.Mutex
	outsideStop chan struct{}

	lockFile *os.File
}

// Run 启动应用并阻塞直至退出。
func Run(cfg config.Config) error {
	// ---- 单实例锁 ----
	lock, err := acquireSingleInstance()
	if err != nil {
		return err
	}

	// ---- 剪贴板历史 ----
	st, err := store.New(cfg.MaxEntries)
	if err != nil {
		lock.Close()
		return err
	}

	// ---- GC 调优 ----
	// 默认 GOGC=100 意味着堆要涨到存活集的两倍才回收。本程序的堆主要是
	// 历史文本与行数据，收紧到 50 只多花极少的 GC CPU（空闲时实测 CPU 仍为
	// 0 滴答），换来面板态约 1.4MB 的常驻下降。
	debug.SetGCPercent(50)

	// ---- GTK ----
	// gotk3 的 finalizer 默认直接在 runtime 的 finalizer goroutine 里调
	// g_object_unref，而 GTK/GLib 的对象销毁不是线程安全的：实测在那种线程
	// 上释放 pixbuf 会偶发 "SIGSEGV: signal arrived during cgo execution"。
	// 官方为此留了 glib.FinalizerStrategy，这里改成把释放动作投递回主循环。
	glib.FinalizerStrategy = func(f glib.Finalizer) {
		glib.IdleAdd(func() bool {
			f()
			return false
		})
	}

	// XInitThreads 必须排在 gtk.Init 之前：GDK 在 gtk.Init 里会打开自己的
	// display，而 Xlib 的线程锁只在“还没打开过任何 display”时装得上。
	// 漏掉这一步，本进程的 X11 事件 goroutine 与 GTK 主线程并发进 Xlib
	// 就会随机以 xcb_io.c 的断言失败 abort（详见 x11.InitThreads 注释）。
	x11.InitThreads()
	gtk.Init(nil)
	// X 错误处理器是进程全局的：GDK 的默认处理器遇到 BadWindow 会直接
	// exit(1)。必须在 gtk.Init 之后装我们的链式处理器（保留 GDK 的处理器，
	// 只吞掉「窗口刚好被销毁」这类良性异步错误）。
	x11.InstallErrorHandler()
	// 窗口图标：面板/设置窗口以及任务栏使用与桌面菜单一致的应用图标。
	// 必须在创建任何窗口之前设置默认图标。
	ui.InstallDefaultIcon()

	app := &App{cfg: cfg, st: st, lockFile: lock}

	// X11 连接（快捷键 + 模拟按键 + 鼠标定位）
	app.x, err = x11.Open()
	if err != nil {
		return err
	}
	defer app.x.Close()

	// 系统剪贴板（CLIPBOARD selection）
	display, err := gdk.DisplayGetDefault()
	if err != nil {
		return err
	}
	app.clip, err = gtk.ClipboardGetForDisplay(display, gdk.SELECTION_CLIPBOARD)
	if err != nil {
		return err
	}

	// ---- 面板 ----
	pointerFn := func() (int, int, int, int) {
		x, y := app.x.QueryPointer()
		w, h := app.x.ScreenSize()
		return x, y, w, h
	}
	// 面板直接持有 app.cfg 的地址：设置保存时 a.cfg 整体更新，
	// 面板的 PanelWidth / PanelMaxHeight / TextPreviewLen 也随之生效。
	appPanel, err := ui.NewPanel(&app.cfg, st, app.pasteEntry, pointerFn)
	if err != nil {
		return fmt.Errorf("创建面板失败: %w", err)
	}

	// 焦点补偿：从托盘点击/菜单等非键盘上下文弹出窗口时，
	// Muffin 出于防焦点抢占策略不会把键盘焦点交给新窗口——
	// 面板拿不到焦点则 ↑/↓/Enter 全部失效，设置窗口则无法置顶。
	//
	// 面板采用 rofi/dmenu 同款方案：显示期间 XGrabKeyboard 直接抢占
	// 键盘，所有按键经自有 X11 连接分发，完全不依赖窗口焦点；
	// 同时用 EWMH _NET_ACTIVE_WINDOW 消息请求 WM 正常激活面板
	// （置顶+聚焦，focus-out 自动隐藏仍可用）。
	app.panel = appPanel
	appPanel.OnShown = func() { app.panelShown() }
	appPanel.OnHidden = func() { app.panelHidden() }

	// ---- 全局快捷键 ----
	// 绑定失败要响（用户可能连面板都唤不出来）；绑定成功则只在设置界面
	// 里提示已知的桌面拦截情况，不在每次启动时刷一行“注意”。
	if err := app.bindHotkey(func() { app.togglePanel(appPanel) }); err != nil {
		fmt.Fprintf(os.Stderr, "clipstack: 警告: %v（可在设置界面更换快捷键）\n", err)
	}

	// ---- 托盘图标（系统面板栏运行状态入口） ----
	// 事件经 tray.Events 通道 + glib.IdleAdd 回主线程，与快捷键同一模式。
	// 事件消费必须无条件启动：托盘可能是稍后才注册成功的。
	safeGo("tray-events", func() {
		for ev := range tray.Events {
			switch ev {
			case tray.EvToggle:
				glib.IdleAdd(func() bool {
					app.togglePanel(appPanel)
					return false
				})
			case tray.EvClear:
				glib.IdleAdd(func() bool {
					if app.st.Clear() > 0 {
						appPanel.Hide() // 面板正在显示时同步隐藏（下次 Show 会重建空列表）
					}
					app.updateTrayTip()
					return false
				})
			case tray.EvSettings:
				glib.IdleAdd(func() bool {
					app.showSettings(appPanel)
					return false
				})
			case tray.EvMenu:
				glib.IdleAdd(func() bool {
					app.showTrayMenu(appPanel)
					return false
				})
			case tray.EvRestart:
				glib.IdleAdd(func() bool {
					app.restart()
					return false
				})
			case tray.EvQuit:
				glib.IdleAdd(func() bool {
					app.quit()
					return false
				})
			}
		}
	})

	// 自启往往早于桌面的 SNI watcher：首次注册失败不能就此放弃，否则整个
	// 登录会话都没有图标。用 NameOwnerChanged 信号在 watcher 上线/重启时
	// 重新注册（事件驱动，空闲不轮询），再加一个 30 秒低频兜底。
	app.tryInitTray("启动", false)
	if up, stop, err := tray.WatchWatcher(); err != nil {
		fmt.Fprintf(os.Stderr, "clipstack: 警告: 无法监视托盘服务: %v\n", err)
	} else {
		app.trayWatchStop = stop
		safeGo("tray-watcher", func() {
			for range up {
				glib.IdleAdd(func() bool {
					app.tryInitTray("watcher 上线", true)
					return false
				})
			}
		})
	}
	glib.TimeoutAdd(30000, func() bool {
		if app.tray == nil {
			app.tryInitTray("定时兜底", false)
		}
		return true
	})

	// ---- 剪贴板监听 ----
	// owner-change 是 GTK 事件驱动的信号：剪贴板所有权变化时才触发，
	// 空闲时主循环阻塞在 poll 上，CPU 占用为 0。
	app.clip.Connect("owner-change", func() {
		glib.TimeoutAdd(captureDelayMs, func() bool {
			app.captureClipboard()
			return false
		})
	})

	// ---- 启动时抓取一次当前剪贴板 ----
	glib.TimeoutAdd(400, func() bool {
		app.captureClipboard()
		return false
	})

	// ---- 退出信号：保存并退出 ----
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	safeGo("signal", func() {
		<-sigCh
		glib.IdleAdd(func() bool {
			app.quit()
			return false
		})
	})

	fmt.Fprintf(os.Stderr, "clipstack 已启动：%d 条历史，快捷键 %s（Ctrl+C 退出）\n",
		st.Len(), cfg.Hotkey)
	gtk.Main()

	_ = app.st.Save() // 兜底再存一次
	return nil
}

// quit 保存历史并退出主循环（主线程调用）。
// 显式关闭单实例锁：flock 随进程退出也会释放，但提前关闭能让“重启”
// 拉起的子进程更快拿到锁。
func (a *App) quit() {
	_ = a.st.Save()
	if a.trayWatchStop != nil {
		a.trayWatchStop()
		a.trayWatchStop = nil
	}
	if a.lockFile != nil {
		_ = a.lockFile.Close()
		a.lockFile = nil
	}
	gtk.MainQuit()
}

// restart 重启自身（托盘菜单“重启”）。
//
// 步骤：落盘 → 以分离会话拉起新进程 → 退出当前主循环。
// 新进程带 CLIPSTACK_RESTARTED=1，acquireSingleInstance 会据此短暂重试
// flock：旧进程尚未完全退出时不会立刻报“已在运行”，同时保证新进程
// 不会在旧进程还持有 X11 键盘抓取时抢先绑定快捷键。
func (a *App) restart() {
	_ = a.st.Save()

	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "clipstack: 重启失败（无法定位可执行文件）: %v\n", err)
		a.quit()
		return
	}
	cmd := exec.Command(exe, os.Args[1:]...)
	cmd.Env = append(os.Environ(), "CLIPSTACK_RESTARTED=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // 脱离当前会话，父进程退出不受影响
	if devnull, derr := os.OpenFile(os.DevNull, os.O_RDWR, 0); derr == nil {
		defer devnull.Close()
		cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, devnull, devnull
	}
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "clipstack: 重启失败: %v\n", err)
		a.quit()
		return
	}
	fmt.Fprintf(os.Stderr, "clipstack: 正在重启（新进程 pid=%d）\n", cmd.Process.Pid)
	a.quit()
}

// updateTrayTip 更新托盘运行状态（标题与悬浮提示）。
// tryInitTray 在主线程调用：首次注册，或在 watcher 换了实例后重建托盘图标。
// rebuild=true 时先释放旧连接，否则宿主会残留一个已失效的注册项。
func (a *App) tryInitTray(reason string, rebuild bool) {
	if a.tray != nil {
		if !rebuild {
			return
		}
		a.tray.Close()
		a.tray = nil
	}
	tr, err := tray.New(config.Version)
	if err != nil {
		if reason == "启动" {
			fmt.Fprintf(os.Stderr, "clipstack: 警告: 托盘暂不可用（等待桌面托盘服务就绪）: %v\n", err)
		} else {
			debugf("app: 托盘注册失败（%s）: %v", reason, err)
		}
		return
	}
	a.tray = tr
	a.updateTrayTip()
	debugf("app: 托盘注册成功（%s）", reason)
}

// safeGo 启动长期 goroutine 并隔离 panic。
// Go 中任意 goroutine 的 panic 都会终止整个进程；后台有 X11 事件循环、
// 托盘事件分发等多个长期 goroutine，单个回调出错不该让剪贴板历史整个退出。
func safeGo(name string, fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				fmt.Fprintf(os.Stderr, "clipstack: 后台任务 %s 异常（已隔离）: %v\n%s\n",
					name, r, debug.Stack())
			}
		}()
		fn()
	}()
}

func (a *App) updateTrayTip() {
	if a.tray == nil {
		return
	}
	a.tray.SetCount(a.st.Len())
	a.tray.SetHotkey(a.cfg.Hotkey)
}

// togglePanel 弹出面板前记录“粘贴目标窗口”——
// 即当前持有键盘焦点的窗口（用户即将把内容粘进去的地方）。
func (a *App) togglePanel(panel *ui.Panel) {
	if !panel.IsVisible() {
		a.pasteTarget = a.x.FocusedWindow()
	}
	panel.Toggle()
}

// forceFocus 强制把窗口提到最前并赋予键盘焦点（主线程调用）。
func (a *App) forceFocus(xid uint64) {
	if xid == 0 {
		debugf("app: forceFocus 未找到目标窗口")
		return
	}
	debugf("app: forceFocus xid=0x%x", xid)
	a.x.RaiseWindow(xid)
	a.x.SetInputFocus(xid)
}

// focusSoonByTitle 在 60/250/600ms 三个时间点按标题查找窗口并强制聚焦：
// 刚映射的窗口 WM 可能异步回收焦点，需重试；标题须与 set_title 完全一致。
func (a *App) focusSoonByTitle(title string) {
	for _, d := range []uint{60, 250, 600} {
		glib.TimeoutAdd(d, func() bool {
			a.forceFocus(a.x.FindToplevelByTitle(title))
			return false
		})
	}
}

// panelShown 面板弹出：抓取导航键 + 请求 WM 激活 + 启动“点击外部隐藏”监视（主线程调用）。
func (a *App) panelShown() {
	// 只被动抓取 ↑/↓/Enter/Esc，而不是抢占整个键盘：
	//   - 不依赖窗口焦点（Muffin 出于防焦点抢占策略常常不给新窗口焦点）；
	//   - 不会被输入法（fcitx/ibus）持有的活动键盘抓取挡住——
	//     这正是“方向键完全不响应”的根因。
	if n, failed := a.x.GrabNavKeys(); n > 0 {
		a.hotMu.Lock()
		a.panelGrabbed = true
		a.hotMu.Unlock()
		names := ""
		for i, nm := range x11.NavKeyNames {
			if failed&(1<<uint(i)) != 0 {
				names += " " + nm
			}
		}
		debugf("app: 导航键抓取成功（%d 个键），失败键:%s", n, names)
		// 抓取期间忽略 focus-out：抓取本身会让面板收到 FocusOut
		if a.panel != nil {
			a.panel.SetIgnoreFocusOut(true)
		}
	} else {
		debugf("app: 导航键抓取失败，退回窗口焦点方案")
		a.focusSoonByTitle("clipstack")
	}
	a.x.ActivateWindow(a.x.FindToplevelByTitle("clipstack"))
	// 订阅根窗口按钮事件：桌面区域的点击即时到达，不必等轮询
	a.x.SelectRootButtonPress(true)
	a.startOutsideWatch()
}

// panelHidden 面板隐藏：释放导航键抓取并停止监视（主线程调用）。
func (a *App) panelHidden() {
	a.hotMu.Lock()
	a.panelGrabbed = false
	a.hotMu.Unlock()
	a.x.UngrabNavKeys()
	a.x.SelectRootButtonPress(false)
	a.stopOutsideWatch()
	if a.panel != nil {
		a.panel.SetIgnoreFocusOut(false)
	}
}

// pointInPanel 判断根窗口坐标 (x, y) 是否落在面板矩形内。
// 供“点击外部自动隐藏”使用；面板未布局完成（宽高 <=1）时按“内部”处理，
// 避免刚弹出就被误判为外部点击。
func (a *App) pointInPanel(x, y int) bool {
	if a.panel == nil {
		return false
	}
	px, py, w, h := a.panel.Rect()
	if w <= 1 || h <= 1 {
		return true
	}
	return x >= px && x < px+w && y >= py && y < py+h
}

// startOutsideWatch 面板可见期间监视鼠标：一旦在面板矩形外按下左/中/右键，
// 立即隐藏面板——实现“点击面板以外区域自动隐藏”。
//
// 为什么需要一个监视 goroutine：面板并不总能拿到键盘焦点（Muffin 防焦点抢占），
// 拿不到焦点时 GTK 的 focus-out-event 根本不会触发，光靠它无法感知外部点击。
// 监视仅在面板可见时运行（120ms 一次 XQueryPointer，开销可忽略），面板隐藏即退出。
func (a *App) startOutsideWatch() {
	if a.panel == nil {
		return
	}
	a.stopOutsideWatch()

	stop := make(chan struct{})
	a.outMu.Lock()
	a.outsideStop = stop
	a.outMu.Unlock()

	safeGo("outside-click", func() {
		t := time.NewTicker(40 * time.Millisecond)
		defer t.Stop()
		// 初始按键状态：面板可能是被鼠标点击唤起的，此时按键可能仍处于按下状态，
		// 直接置位可避免刚弹出就被判定为“外部点击”。
		_, _, m0 := a.x.PointerState()
		down := m0&(1<<8|1<<9|1<<10) != 0
		for {
			select {
			case <-stop:
				return
			case <-t.C:
			}
			if !a.panel.IsVisible() {
				return
			}
			px, py, mask := a.x.PointerState()
			pressed := mask&(1<<8|1<<9|1<<10) != 0
			if pressed && !down {
				inside := a.pointInPanel(px, py)
				debugf("app: 轮询到点击 (%d,%d) inside=%v", px, py, inside)
				if !inside {
					glib.IdleAdd(func() bool {
						a.panel.Hide()
						return false
					})
					return
				}
			}
			down = pressed
		}
	})
}

// stopOutsideWatch 停止外部点击监视（幂等）。
func (a *App) stopOutsideWatch() {
	a.outMu.Lock()
	stop := a.outsideStop
	a.outsideStop = nil
	a.outMu.Unlock()
	if stop != nil {
		close(stop)
	}
}

// isPanelGrabbed 查询面板是否持有键盘抓取。
func (a *App) isPanelGrabbed() bool {
	a.hotMu.Lock()
	defer a.hotMu.Unlock()
	return a.panelGrabbed
}

// showTrayMenu 在托盘图标处弹出应用自绘的右键菜单（主线程调用）。
func (a *App) showTrayMenu(panel *ui.Panel) {
	// 菜单锚定在托盘图标处：坐标由桌面在调用 ContextMenu 时给出。
	x, y := 0, 0
	if a.tray != nil {
		x, y = a.tray.MenuPos()
	}
	ui.ShowTrayMenu(x, y, ui.TrayMenuCallbacks{
		OpenPanel: func() { a.togglePanel(panel) },
		Settings:  func() { a.showSettings(panel) },
		Clear: func() {
			if a.st.Clear() > 0 {
				panel.Hide()
			}
			a.updateTrayTip()
		},
		Restart: func() { a.restart() },
		Quit:    func() { a.quit() },
	})
}

// showSettings 打开（或聚焦已打开的）设置窗口。
func (a *App) showSettings(panel *ui.Panel) {
	if a.settings != nil && !a.settings.Hidden() {
		a.settings.Present()
		a.focusSoonByTitle("clipstack 设置")
		return
	}
	pointerFn := func() (int, int, int, int) {
		x, y := a.x.QueryPointer()
		w, h := a.x.ScreenSize()
		return x, y, w, h
	}
	sw, err := ui.NewSettings(&a.cfg, pointerFn, func(nc config.Config) {
		a.applySettings(panel, nc)
	}, func(pct int) {
		// 滑块拖动中的实时预览：只改窗口不透明度，不写配置
		panel.SetOpacity(pct)
	}, func(family string, size int) {
		// 切换字体/拖动字号时的实时预览：只改面板样式，不写配置
		panel.SetFont(family, size)
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "clipstack: 设置窗口创建失败: %v\n", err)
		return
	}
	a.settings = sw
	// 打开设置时不再预置任何“说明”文字：状态行只用于反馈真实的绑定结果
	// （保存后由 applySettings 写入成功/冲突原因），平时保持为空。
	sw.Show()
	a.focusSoonByTitle("clipstack 设置") // 强制置顶+聚焦：否则被压在其他应用后面
}

// applySettings 保存新配置并即时生效（主线程调用）。
func (a *App) applySettings(panel *ui.Panel, nc config.Config) {
	old := a.cfg
	a.cfg = nc // 面板持有 &a.cfg，赋值即同步
	if err := a.cfg.Save(); err != nil {
		fmt.Fprintf(os.Stderr, "clipstack: 配置保存失败: %v\n", err)
	}
	debugf("app: 应用设置 theme %q→%q hotkey %q→%q max %d→%d",
		old.Theme, nc.Theme, old.Hotkey, nc.Hotkey, old.MaxEntries, nc.MaxEntries)

	if nc.Hotkey != old.Hotkey {
		if err := a.rebindHotkey(nc.Hotkey); err != nil {
			// 不做任何“自动改用备选组合”：用户选什么就是什么，冲突请用户自己改。
			fmt.Fprintf(os.Stderr, "clipstack: 快捷键 %s 绑定失败: %v\n", nc.Hotkey, err)
			if a.settings != nil {
				a.settings.SetHotkeyStatus("绑定失败：" + err.Error())
			}
		} else if a.settings != nil {
			a.settings.SetHotkeyStatus("已绑定 " + nc.Hotkey)
		}
		if a.settings != nil {
			a.settings.SetHotkeyLabel(a.cfg.Hotkey)
		}
	}
	if nc.Theme != old.Theme {
		panel.SetTheme(nc.Theme)
	}
	if nc.MaxEntries != old.MaxEntries {
		a.st.SetMax(nc.MaxEntries)
	}
	// 不透明度：拖动时已经通过 onOpacity 预览过，这里做一次幂等的最终落地，
	// 保证“没拖滑块、只改配置文件字段”这类路径也能生效。
	if nc.PanelOpacity != old.PanelOpacity {
		panel.SetOpacity(nc.PanelOpacity)
	}
	// 字体：同样先由设置界面实时预览过，这里做一次幂等的最终落地，
	// 覆盖“直接改配置文件、只点了保存”的路径。
	if nc.PanelFontFamily != old.PanelFontFamily || nc.PanelFontSize != old.PanelFontSize {
		panel.SetFont(nc.PanelFontFamily, nc.PanelFontSize)
		debugf("app: 面板字体 %q/%dpx → %q/%dpx",
			old.PanelFontFamily, old.PanelFontSize, nc.PanelFontFamily, nc.PanelFontSize)
	}
	a.updateTrayTip()
}

// rebindHotkey 运行期重绑全局快捷键（设置界面保存时调用）。
// 只尝试用户指定的组合，失败即返回错误由界面提示，绝不悄悄换成别的键。
// 主线程调用。
func (a *App) rebindHotkey(spec string) error {
	a.hotMu.Lock()
	if a.hotKeycode != 0 {
		a.x.UngrabHotkey(a.hotKeycode, a.hotMods)
		a.hotKeycode, a.hotMods = 0, 0
	}
	a.hotMu.Unlock()

	mods, keysym, err := x11.ParseHotkey(spec)
	if err != nil {
		return err
	}
	kc := a.x.Keycode(keysym)
	if kc == 0 {
		return fmt.Errorf("按键无法映射到键码（%s）", spec)
	}
	if n := a.x.GrabHotkey(kc, mods); n == 0 {
		return fmt.Errorf("%s 已被桌面或其他程序占用，请换一个组合", spec)
	}
	a.hotMu.Lock()
	a.hotKeycode, a.hotMods = kc, mods
	a.hotMu.Unlock()
	a.cfg.Hotkey = spec
	a.cfg.HotkeyCustom = true
	debugf("app: 快捷键已重绑为 %s（keycode=%d mods=0x%x）", spec, kc, mods)
	return nil
}

// bindHotkey 解析并抓取全局快捷键，随后启动监听 goroutine。
// 只按配置里的组合绑定一次：失败就返回错误（由调用方提示用户改配置），
// 不再像早期版本那样自动降级到 Ctrl+Alt+v 等备选组合。
func (a *App) bindHotkey(toggle func()) error {
	spec := a.cfg.Hotkey
	mods, keysym, err := x11.ParseHotkey(spec)
	if err != nil {
		return err
	}
	kc := a.x.Keycode(keysym)
	if kc == 0 {
		return fmt.Errorf("按键无法映射到键码（%s）", spec)
	}
	if n := a.x.GrabHotkey(kc, mods); n == 0 {
		return fmt.Errorf("%s 已被桌面或其他程序占用，请在设置里换一个组合", spec)
	}
	a.hotMu.Lock()
	a.hotKeycode, a.hotMods = kc, mods
	a.hotMu.Unlock()
	debugf("app: 快捷键 %s 绑定成功（keycode=%d mods=0x%x）", spec, kc, mods)
	{
		safeGo("x11-events", func() {
			// 独立 goroutine：XNextEvent 阻塞等待按键事件（空闲零 CPU）。
			// 两种模式：
			//   1) 面板键盘抓取期间（panelGrabbed）：所有按键送达本连接，
			//      ↑/↓/Enter/Esc 转发为面板导航动作，快捷键关闭面板；
			//   2) 平时：只有全局快捷键按下时唤起面板。
			// 只有按下（press）时才动作，抬起忽略。
			navUp := a.x.Keycode(x11.KeysymUp)
			navDown := a.x.Keycode(x11.KeysymDown)
			navRet := a.x.Keycode(x11.KeysymReturn)
			navKP := a.x.Keycode(x11.KeysymKPEnter)
			navEsc := a.x.Keycode(x11.KeysymEsc)
			for {
				ev := a.x.NextKey()
				if ev.Kind == x11.EvButtonPress {
					// 根窗口（桌面区域）上的鼠标按下：面板可见时即“点到外部”
					if a.isPanelGrabbed() && a.panel != nil && a.panel.IsVisible() {
						if !a.pointInPanel(ev.X, ev.Y) {
							debugf("app: 根窗口点击 (%d,%d) → 隐藏面板", ev.X, ev.Y)
							glib.IdleAdd(func() bool { a.panel.Hide(); return false })
						}
					}
					continue
				}
				if ev.Kind != x11.EvKeyPress {
					continue
				}
				keycode, state := ev.Keycode, ev.State
				if a.isPanelGrabbed() {
					debugf("app: 导航键 keycode=%d", keycode)
					switch keycode {
					case navUp:
						glib.IdleAdd(func() bool { a.panel.NavUp(); return false })
					case navDown:
						glib.IdleAdd(func() bool { a.panel.NavDown(); return false })
					case navRet, navKP:
						glib.IdleAdd(func() bool { a.panel.ActivateSel(); return false })
					case navEsc:
						glib.IdleAdd(func() bool { a.panel.Close(); return false })
					default:
						// 快捷键本体（如 Ctrl+Alt+V）在面板打开时 = 关闭面板
						a.hotMu.Lock()
						kc, mods := a.hotKeycode, a.hotMods
						a.hotMu.Unlock()
						if keycode == kc && x11.ModsMatch(state, mods) {
							glib.IdleAdd(func() bool { toggle(); return false })
						}
					}
					continue
				}
				a.hotMu.Lock()
				kc, mods := a.hotKeycode, a.hotMods
				a.hotMu.Unlock()
				debugf("app: 收到按键 keycode=%d state=0x%x（期望 kc=%d mods=0x%x）",
					keycode, state, kc, mods)
				if keycode != kc || !x11.ModsMatch(state, mods) {
					continue
				}
				debugf("app: 快捷键命中 → 切换面板")
				glib.IdleAdd(func() bool {
					toggle()
					return false
				})
			}
		})
	}
	return nil
}

// debugf 在设置 CLIPSTACK_DEBUG 环境变量时输出调试日志。
func debugf(format string, args ...interface{}) {
	if os.Getenv("CLIPSTACK_DEBUG") == "" {
		return
	}
	fmt.Fprintf(os.Stderr, "clipstack[debug]: "+format+"\n", args...)
}

// captureClipboard 读取当前剪贴板并记入历史（主线程调用）。
//
// 顺序很重要：文件 → 文本 → 图片。文件管理器复制文件时，剪贴板里既有
// text/uri-list，也有一份“路径文本”；先读文本就会把文件记成一条普通文本
// 记录，粘贴时自然只能粘出路径（历史遗留的“粘出来是路径”就是这么来的）。
func (a *App) captureClipboard() {
	// 重入保护：读取 selection 会跑嵌套主循环，期间可能又触发
	// owner-change 定时器；把重复请求合并成一次稍后的重读，绝不嵌套。
	if a.capturing {
		a.capturePending = true
		return
	}
	a.capturing = true
	defer func() {
		a.capturing = false
		if a.capturePending {
			a.capturePending = false
			glib.TimeoutAdd(captureDelayMs, func() bool {
				a.captureClipboard()
				return false
			})
		}
	}()

	// ---- 文件（只记引用路径，不碰磁盘上的文件）----
	if paths := filecb.Read(a.clip); len(paths) > 0 {
		debugf("捕获文件引用 %d 个: %v", len(paths), paths)
		if a.isSelfWriteFiles(paths) {
			debugf("跳过：自身写入的文件")
			return
		}
		// 记录前筛掉已经不存在的路径：不把死路径塞进历史。
		if keep := fileclip.Existing(paths); len(keep) > 0 {
			if a.st.AddFiles(keep) {
				a.scheduleSave()
				a.updateTrayTip()
			}
			return
		}
		// 全部路径都失效（U 盘已拔出等）：不拦着，让后面的文本分支把用户
		// 当时复制到的文本记下来，总比什么都不记强。
		debugf("文件引用都不可用，降级按文本捕获: %v", paths)
	}

	// 抑制窗口内、内容与自身写入一致 → 忽略（防止粘贴回环）
	if text, err := a.clip.WaitForText(); err == nil && text != "" {
		debugf("捕获文本 %d 字节", len(text))
		if a.isSelfWrite(text) {
			debugf("跳过：自身写入")
			return
		}
		if a.st.AddText(text, a.cfg.MaxTextBytes) {
			a.scheduleSave()
			a.updateTrayTip() // 条数变化 → 同步托盘状态
		}
		return
	} else if err != nil {
		debugf("WaitForText 失败: %v", err)
	}
	// 文本为空 → 尝试图片
	pix, err := a.clip.WaitForImage()
	if err != nil || pix == nil {
		debugf("无图片内容 (err=%v)", err)
		return
	}
	debugf("捕获图片 %dx%d", pix.GetWidth(), pix.GetHeight())
	a.captureImage(pix)
}

// captureImage 把 Pixbuf 落盘为 PNG 并记入历史。
func (a *App) captureImage(pix *gdk.Pixbuf) {
	w, h := pix.GetWidth(), pix.GetHeight()
	if w <= 0 || h <= 0 {
		return
	}
	// 临时文件与最终文件同目录，保证 os.Rename 不跨文件系统
	tmp := a.st.TempImagePath()
	if err := pix.SavePNG(tmp, 6); err != nil {
		return
	}
	data, err := os.ReadFile(tmp)
	if err != nil {
		_ = os.Remove(tmp)
		return
	}
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:4])
	// 抑制窗口内：内容指纹一致 → 跳过；尺寸与刚粘贴的图片一致 → 同样视为
	// 自身写入（GTK 从剪贴板读回时重新编码，字节级指纹必然不同）。
	if a.selfWriteHash == hash && time.Since(a.selfWriteUntil) < selfWriteWindow {
		_ = os.Remove(tmp)
		return
	}
	if w == a.selfWriteW && h == a.selfWriteH && time.Since(a.selfWriteUntil) < selfWriteWindow {
		_ = os.Remove(tmp)
		return
	}
	if a.st.AddImageFile(tmp, w, h, hash) {
		a.scheduleSave()
		a.updateTrayTip() // 与文本路径一致：条数变化同步托盘标题/悬浮提示
	}
}

// isSelfWrite 判断文本是否为本进程刚写入剪贴板的内容。
func (a *App) isSelfWrite(text string) bool {
	if time.Since(a.selfWriteUntil) > selfWriteWindow || a.selfWriteHash == "" {
		return false
	}
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:4]) == a.selfWriteHash
}

// isSelfWriteFiles 判断剪贴板里的文件集合是否为本进程刚写入的。
func (a *App) isSelfWriteFiles(paths []string) bool {
	if a.selfWriteFiles == "" || time.Since(a.selfWriteUntil) > selfWriteWindow {
		return false
	}
	return a.selfWriteFiles == fileclip.Key(fileclip.Normalize(paths))
}

// markSelfWriteFiles 记录一次自身的文件写入（防粘贴回环）。
//
// 除了文件指纹，还把「纯文本兜底」的指纹一起记下来：某些剪贴板管理器
// 在本程序让出所有权后，只保留文本目标，于是 owner-change 时读到的就是
// 那串路径文本——不拦住就会多出一条“路径文本”历史（正是本 bug 的表象）。
func (a *App) markSelfWriteFiles(paths []string) {
	paths = fileclip.Normalize(paths)
	a.selfWriteFiles = fileclip.Key(paths)
	sum := sha256.Sum256([]byte(strings.Join(paths, "\n")))
	a.selfWriteHash = hex.EncodeToString(sum[:4])
	a.selfWriteW, a.selfWriteH = 0, 0
	a.selfWriteUntil = time.Now().Add(selfWriteWindow)
}

// markSelfWrite 记录一次自身写入，用于抑制紧随其后的 owner-change 捕获。
func (a *App) markSelfWrite(data []byte) {
	sum := sha256.Sum256(data)
	a.selfWriteHash = hex.EncodeToString(sum[:4])
	a.selfWriteUntil = time.Now().Add(selfWriteWindow)
	a.selfWriteW, a.selfWriteH = 0, 0
	a.selfWriteFiles = ""
}

// markSelfWriteImage 记录一次自身写入的图片。
// 额外保存尺寸：GTK 从剪贴板读回时会重新编码 PNG，字节指纹必然不同，
// 尺寸一致 + 抑制窗口内同样视为自身写入。
func (a *App) markSelfWriteImage(data []byte, w, h int) {
	a.markSelfWrite(data)
	a.selfWriteW, a.selfWriteH = w, h
}

// pasteEntry 是面板选中条目后的完整粘贴流程：
// 写剪贴板 → （面板已随选中隐藏）→ 等焦点归还目标窗口 → 模拟 Ctrl+V。
func (a *App) pasteEntry(index int) {
	e, ok := a.st.Get(index)
	if !ok {
		return
	}

	switch e.Kind {
	case store.KindText:
		a.markSelfWrite([]byte(e.Text))
		a.clip.SetText(e.Text)
	case store.KindImage:
		pix, err := gdk.PixbufNewFromFile(a.st.ImagePath(e))
		if err != nil {
			return
		}
		if data, err := os.ReadFile(a.st.ImagePath(e)); err == nil {
			a.markSelfWriteImage(data, e.W, e.H)
		}
		a.clip.SetImage(pix)
	case store.KindFile:
		// 历史里存的是路径，粘贴时把路径重新变成“文件”交给目标程序。
		// 先筛存在性：文件可能已被用户删掉或所在卷未挂载，此时宁可什么都不
		// 粘，也不能把死路径当文件塞过去。
		paths := fileclip.Existing(e.Files)
		if len(paths) == 0 {
			fmt.Fprintf(os.Stderr, "clipstack: 文件已不存在，无法粘贴: %v\n", e.Files)
			return
		}
		a.markSelfWriteFiles(paths)
		if err := filecb.Set(a.clip, paths); err != nil {
			fmt.Fprintf(os.Stderr, "clipstack: 写入文件剪贴板失败: %v\n", err)
			return
		}
		debugf("粘贴文件 %d 个: %v", len(paths), paths)
	}

	// 等窗口管理器把键盘焦点归还给目标窗口（弹出面板前记录），
	// 再模拟 Ctrl+V。WM 还原焦点是异步的：固定延迟会在 WM 较慢时
	// 把按键送进错误的窗口，这里改为轮询焦点、最多等 800ms。
	//
	// 剪贴板所有权是异步的，但 GTK 在本进程主循环中应答 selection
	// 请求——本进程常驻，目标应用粘贴时随时可取到内容。
	target := a.pasteTarget
	safeGo("paste-delay", func() {
		// 先让 GTK 完成 CLIPBOARD 所有权声明（主循环异步应答 selection），
		// 否则目标应用按下 Ctrl+V 时读到的还是旧的剪贴板内容。
		// 可通过配置 paste_delay_ms 调整（下限 120ms，网络应用恢复较慢时调大）。
		ownershipDelay := time.Duration(a.cfg.PasteDelayMs) * time.Millisecond
		if ownershipDelay < 120*time.Millisecond {
			ownershipDelay = 120 * time.Millisecond
		}
		time.Sleep(ownershipDelay)
		if target == 0 {
			// 未能记录目标窗口（面板弹出时无焦点窗口）→ 用固定短延迟兜底
			time.Sleep(120 * time.Millisecond)
		} else {
			deadline := time.Now().Add(800 * time.Millisecond)
			for time.Now().Before(deadline) {
				time.Sleep(30 * time.Millisecond)
				// 焦点已回到目标窗口 → 可以粘贴
				if a.x.FocusedWindow() == target {
					break
				}
			}
		}
		a.x.FakeCtrlV()
	})
}

// scheduleSave 防抖保存：800ms 内的多次变更合并为一次写盘。
func (a *App) scheduleSave() {
	if a.savePending {
		return
	}
	a.savePending = true
	glib.TimeoutAdd(800, func() bool {
		_ = a.st.Save()
		a.savePending = false
		return false
	})
}

// acquireSingleInstance 用 flock 保证只有一个 clipstack 实例
// （双开会导致两个进程互相抢剪贴板所有权与快捷键）。
func acquireSingleInstance() (*os.File, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(home, ".local", "share", "clipstack")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	// “重启”拉起的新进程会短暂重试：等旧进程退出并释放 flock。
	deadline := time.Now().Add(3 * time.Second)
	restarted := os.Getenv("CLIPSTACK_RESTARTED") != ""
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !restarted || time.Now().After(deadline) {
			f.Close()
			return nil, fmt.Errorf("clipstack 已在运行（lock: %s）", f.Name())
		}
		time.Sleep(50 * time.Millisecond)
	}
}
