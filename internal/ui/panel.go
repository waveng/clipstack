// Package ui 实现弹出式历史面板：无边框置顶窗口 + 可滚动列表。
//
// 交互模型：
//   - 面板获得键盘焦点后，↑/↓ 在条目间移动高亮（GTK ListBox 原生行为），
//     Enter 触发 row-activated，Escape 关闭；
//   - 鼠标单击条目直接选中并粘贴（button-press-event）；
//   - 滚轮滚动由 ScrolledWindow 原生处理；
//   - 面板失去焦点（focus-out-event）自动隐藏。
package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gotk3/gotk3/gdk"
	"github.com/gotk3/gotk3/glib"
	"github.com/gotk3/gotk3/gtk"
	"github.com/gotk3/gotk3/pango"

	"clipstack/internal/config"
	"clipstack/internal/store"
)

// rowHeight 估算单条历史的行高（窗口高度、滚动定位都用它）。
//
// 两行文字（正文 + 次要信息）约 2.8 倍字号，加行内 padding 10px、
// 行间 margin 2px 与内容 margin 8px。字号 12 时约 54px（旧版固定值 46px
// 其实偏小，只是有 420px 上限兜着没暴露）；字号变大时必须同步变大，
// 否则窗口算矮、最后一条被裁掉。
func (p *Panel) rowHeight() int {
	return p.fontSize*2 + 30
}

// PointerFunc 提供鼠标位置与屏幕尺寸（由 app 注入，来自 X11 连接）。
type PointerFunc func() (mx, my, screenW, screenH int)

// Panel 是历史记录弹出面板。
type Panel struct {
	cfg      *config.Config
	store    *store.Store
	win      *gtk.Window
	list     *gtk.ListBox
	scroll   *gtk.ScrolledWindow
	rows     []*gtk.ListBoxRow
	sel      int    // 当前高亮条目下标（自管键盘导航状态）
	theme    string // 当前生效主题（"light"/"dark"/"auto"），用于幂等换肤
	opacity  int    // 当前背景不透明度（百分比 40–100），100 = 完全不透明
	fontFam  string // 当前字体族（空串 = 跟随系统默认）
	fontSize int    // 当前正文字号（px，11–20）
	glass    bool   // true = RGBA visual + CSS rgba 背景（文字实心）；false = 整窗 opacity 回退
	onPaste  func(index int)
	pointer  PointerFunc
	OnShown  func() // 弹出后回调（应用层抓取导航键用），主线程调用
	OnHidden func() // 隐藏后回调（应用层释放导航键用），主线程调用

	// ignoreFocusOut 为真时忽略 focus-out-event。导航键抓取生效期间置真：
	// 键盘抓取本身会引发 FocusOut，不能把它当成“用户点到别处”。
	ignoreFocusOut bool
}

// NewPanel 构建面板窗口（不显示）。
func NewPanel(cfg *config.Config, st *store.Store, onPaste func(int), pointer PointerFunc) (*Panel, error) {
	win, err := gtk.WindowNew(gtk.WINDOW_TOPLEVEL)
	if err != nil {
		return nil, err
	}
	win.SetName("clipstack-panel")
	win.SetTitle("clipstack")
	win.SetIconName(appIconName) // 与 .desktop / 托盘一致的图标
	win.SetDecorated(false)      // 无系统标题栏/边框
	win.SetResizable(false)      // 固定宽度，高度按内容计算
	win.SetSkipTaskbarHint(true) // 不出现在任务栏
	win.SetSkipPagerHint(true)   // 不出现在工作区切换器
	win.SetKeepAbove(true)       // 始终置顶（覆盖在任意应用上方）
	win.SetTypeHint(gdk.WINDOW_TYPE_HINT_UTILITY)
	win.SetDefaultSize(cfg.PanelWidth, 300)

	// 玻璃模式：窗口改用 RGBA visual，背景 alpha 交给 CSS，文字保持实心。
	// 必须在 Realize 之前调用（SetVisual 对已 realize 的窗口无效）。
	// 返回 false 时退回“整窗 opacity”（见 applyOpacity）。
	glass := SetupGlassWindow(win)

	scroll, err := gtk.ScrolledWindowNew(nil, nil)
	if err != nil {
		return nil, err
	}
	scroll.SetPolicy(gtk.POLICY_NEVER, gtk.POLICY_AUTOMATIC) // 竖向按需滚动（滚轮）
	scroll.SetShadowType(gtk.SHADOW_NONE)

	list, err := gtk.ListBoxNew()
	if err != nil {
		return nil, err
	}
	list.SetSelectionMode(gtk.SELECTION_BROWSE) // 单选 + 键盘浏览

	scroll.Add(list)
	win.Add(scroll)

	p := &Panel{
		cfg:     cfg,
		store:   st,
		win:     win,
		list:    list,
		scroll:  scroll, // 滚动区（scrollToSel 依赖；漏赋值会让 GetVAdjustment 断言失败）
		onPaste: onPaste,
		pointer: pointer,
		glass:   glass,
	}

	// 失焦自动隐藏（需求 2）。签名取 0 参数：gotk3 允许回调参数少于信号参数。
	win.Connect("focus-out-event", func() bool {
		// 导航键抓取生效期间必须忽略 focus-out：
		// 被动键盘抓取（XGrabKey）一旦激活，X 服务器会把键盘焦点转移到
		// grab 窗口（root），面板随即收到 FocusOut——若照旧隐藏，用户
		// 一按方向键面板就消失。此期间的“点击外部隐藏”由应用层的
		// 指针监视负责（见 app.startOutsideWatch）。
		if p.ignoreFocusOut {
			debugf("panel: focus-out 被忽略（导航键抓取中）")
			return false
		}
		debugf("panel: focus-out → hide")
		p.Hide()
		return false
	})

	// 键盘导航：全部在窗口级处理，不依赖 ListBox 行焦点的建立情况——
	// 弹出时行的 GrabFocus 与 WM 赋焦存在竞态，原生导航会因此失效。
	//   ↑/↓ 移动高亮并滚动到可见；Enter/KP_Enter 粘贴；Escape 关闭。
	win.Connect("key-press-event", func(w *gtk.Window, e *gdk.Event) bool {
		ke := gdk.EventKeyNewFromEvent(e)
		if ke == nil {
			return false
		}
		debugf("panel: key-press keyval=0x%x rows=%d toplevel-focus=%v",
			ke.KeyVal(), len(p.rows), p.win.HasToplevelFocus())
		switch ke.KeyVal() {
		case keyEscape:
			p.Hide()
			return true
		case keyUp:
			p.moveSel(-1)
			return true
		case keyDown:
			p.moveSel(+1)
			return true
		case keyReturn, keyKPEnter, keyISOEnter:
			if p.sel >= 0 && p.sel < len(p.rows) {
				p.pasteAsync(p.sel)
			}
			return true
		}
		return false
	})

	// 鼠标双击同样触发 row-activated（单击由行内 button-press 处理）。
	list.Connect("row-activated", func(l *gtk.ListBox, r *gtk.ListBoxRow) {
		if idx := r.GetIndex(); idx >= 0 {
			p.pasteAsync(idx)
		}
	})

	p.theme = cfg.Theme
	p.opacity = config.ClampOpacity(cfg.PanelOpacity)
	p.fontFam = cfg.PanelFontFamily
	p.fontSize = config.ClampFontSize(cfg.PanelFontSize)
	// 玻璃模式下 alpha 走 CSS，必须在窗口有 GdkWindow 之后（panelBG 调试读数依赖它）。
	// 这里先主动 Realize（建 GdkWindow 但不显示），随后 applyOpacity 一次落地。
	win.Realize()
	win.Connect("map-event", func() bool {
		p.applyOpacity()
		return false // 继续默认处理
	})
	p.applyOpacity() // 幂等；内部会按 glass/回退两条路径分别处理
	return p, nil
}

// moveSel 移动高亮条目（delta 为 -1/+1），并滚动到可视范围。
func (p *Panel) moveSel(delta int) {
	if len(p.rows) == 0 {
		return
	}
	p.sel += delta
	if p.sel < 0 {
		p.sel = 0
	}
	if p.sel >= len(p.rows) {
		p.sel = len(p.rows) - 1
	}
	debugf("panel: moveSel → %d", p.sel)
	p.list.SelectRow(p.rows[p.sel])
	p.scrollToSel()
}

// scrollToSel 把高亮条目滚到滚动区中部（行高统一，按 index 估算位置）。
func (p *Panel) scrollToSel() {
	adj := p.scroll.GetVAdjustment()
	if adj == nil {
		return
	}
	page := adj.GetPageSize()
	upper := adj.GetUpper()
	row := float64(p.rowHeight())
	target := float64(p.sel)*row - page/2 + row/2
	if target < 0 {
		target = 0
	}
	if max := upper - page; max > 0 && target > max {
		target = max
	}
	adj.SetValue(target)
}

// pasteAsync 隐藏面板后回调 onPaste（粘贴流程要求面板先让出键盘焦点）。
func (p *Panel) pasteAsync(idx int) {
	if p.onPaste == nil {
		return
	}
	p.Hide()
	p.onPaste(idx)
}

// Toggle 面板可见则隐藏，否则重建列表并弹出。
func (p *Panel) Toggle() {
	if p.win.GetVisible() {
		p.Hide()
		return
	}
	p.Show()
}

// Hide 隐藏面板。
//
// 隐藏时立刻销毁列表行，而不是留到下次 Show 的重建里再销毁：GTK 的控件
// 树是 C 侧内存，只有 Destroy/Unref 才会还给 malloc；面板隐藏期间它完全
// 没用，白占着 1–2MB。销毁在本线程（GTK 主线程）同步完成，不依赖 Go 的
// finalizer —— gotk3 的 finalizer 跑在独立的 goroutine 上，在那种线程里
// 调 g_object_unref 会破坏 GTK 的引用计数（实测可触发 SIGSEGV）。
func (p *Panel) Hide() {
	p.win.Hide()
	if p.OnHidden != nil {
		p.OnHidden()
	}
	// 行树与内存回收都推迟到空闲回调：Hide 可能是在条目行的单击/按键回调
	// 里被间接调用的（点击条目→粘贴→关闭面板），在信号处理函数内部把
	// 正在派发事件的控件 Destroy 掉是自找麻烦。晚一帧处理，用户完全无感。
	glib.IdleAdd(func() bool {
		p.clearRows()
		return false
	})
	p.releaseMemory()
}

// releaseMemory 在面板隐藏后的空闲时刻，把刚释放掉的内存真正还给系统。
//
// 单纯 Destroy/清引用是不够的：Go 堆要等一轮 GC 才回收，glibc 的 arena
// 更是把空闲块留在进程里复用，两条链路都不会让 RSS 立刻下降（实测：加
// Destroy 而不加这一步，隐藏后 PSS 一点没变）。这里在 GTK 主线程上依次
// 触发 Go 回收与 malloc_trim，把「面板态」涨上去的那几 MB 交回内核。
//
// 放在空闲回调里而不是 Hide 内联执行：GC 有毫秒级停顿，隐藏路径上不该
// 承担它；面板已经不可见，晚一两帧回收完全没人能感知。
func (p *Panel) releaseMemory() {
	glib.IdleAdd(func() bool {
		debug.FreeOSMemory() // 内部先跑一轮完整 GC，再把空闲 span 还给 OS
		trimMalloc()         // glibc arena 的空闲页
		return false
	})
}

// NavUp 键盘导航：高亮上移一项（键盘抓取模式下由 X11 事件转发）。
func (p *Panel) NavUp() { p.moveSel(-1) }

// NavDown 键盘导航：高亮下移一项。
func (p *Panel) NavDown() { p.moveSel(+1) }

// ActivateSel 触发当前高亮条目的粘贴。
func (p *Panel) ActivateSel() {
	if p.sel >= 0 && p.sel < len(p.rows) {
		p.pasteAsync(p.sel)
	}
}

// Close 关闭面板（键盘抓取模式下 Esc 转发调用）。
func (p *Panel) Close() { p.Hide() }

// IsVisible 面板当前是否可见。
func (p *Panel) IsVisible() bool {
	return p.win.GetVisible()
}

// SetIgnoreFocusOut 设置是否忽略失焦事件（导航键抓取期间必须为真）。
func (p *Panel) SetIgnoreFocusOut(ignore bool) {
	p.ignoreFocusOut = ignore
}

// Rect 返回面板在根窗口坐标系中的矩形 (x, y, w, h)。
// 应用层用它判断鼠标是否点在面板内部（点在外部则自动隐藏）。
func (p *Panel) Rect() (int, int, int, int) {
	x, y := p.win.GetPosition()
	w := p.win.GetAllocatedWidth()
	h := p.win.GetAllocatedHeight()
	if w <= 1 || h <= 1 {
		// 布局尚未完成时退回请求尺寸，避免误判为“点在外部”
		w, h = p.win.GetSize()
	}
	return x, y, w, h
}

// SetTheme 运行期切换面板主题（设置界面保存时调用）。
// 幂等：重复设置同值不会重复注入 provider（内部会先摘掉旧的）。
func (p *Panel) SetTheme(theme string) {
	if theme == "" {
		theme = "auto"
	}
	p.theme = theme
	if p.win == nil || !p.win.GetVisible() {
		return // 隐藏时只记字段，Show() 会按新主题重新生成 CSS
	}
	p.applyOpacity() // 主题与不透明度同源：换肤时按当前 alpha 重新生成 CSS
}

// SetOpacity 运行期调整面板不透明度（设置界面拖动滑块时逐帧调用）。
// 玻璃模式下只改背景 alpha，文字保持实心；回退模式下改窗口属性。
//
// 面板隐藏时（用户在设置窗口里拖滑块，面板一定是隐藏的）只记录数值，
// 把 CSS 重建推迟到下一次 Show——否则每帧都要重建两份 CSS，拖动会发涩。
func (p *Panel) SetOpacity(pct int) {
	pct = config.ClampOpacity(pct)
	p.opacity = pct
	if p.win == nil || !p.win.GetVisible() {
		return
	}
	p.applyOpacity()
}

// SetFont 运行期调整面板字体（设置窗口里改字体族/字号时即时预览）。
//
// 与 SetOpacity 一样：面板隐藏时（用户在设置窗口里操作，面板必然隐藏）
// 只记录字段，等下一次 Show 再重建 CSS，避免每动一格都重建样式。
func (p *Panel) SetFont(family string, size int) {
	p.fontFam = strings.TrimSpace(family)
	p.fontSize = config.ClampFontSize(size)
	if p.win == nil || !p.win.GetVisible() {
		return
	}
	p.applyOpacity() // 主题/透明度/字体同源，一次重建
}

// applyOpacity 把 p.opacity 落地到窗口。
//
// 两条路径：
//
//  1. glass（默认，有合成器 + ARGB visual）：重新生成带 rgba 背景的 CSS。
//     只有背景的半透明，文字/图标/缩略图都是实心——低数值下依然清晰可读。
//  2. 回退：写 _NET_WM_WINDOW_OPACITY，整窗（含文字）一起变淡。
//
// 关于回退路径的一个坑：gotk3 的 (*gtk.Window).SetOpacity 对应 C 的
// gtk_window_set_opacity()，GTK3 里的实现就是
//
//	gdk_window_set_opacity (gtk_widget_get_window (GTK_WIDGET (window)), opacity)
//
// 窗口还没 realize 时 gtk_widget_get_window() 返回 NULL，函数**直接返回、
// 既不下发属性也不缓存**，所以必须在 realize 之后（map-event / ShowAll
// 之后）再写一次，否则合成器拿不到半透明依据，面板看起来完全不透明。
func (p *Panel) applyOpacity() {
	if p.win == nil {
		return
	}
	if p.glass {
		ApplyThemeStyle(p.win, p.theme, float64(p.opacity)/100,
			Font{Family: p.fontFam, Size: p.fontSize})
		p.win.QueueDraw()
		return
	}
	if w, err := p.win.GetWindow(); err != nil || w == nil {
		return // 尚未 realize，等 map-event / Show 再来
	}
	p.win.SetOpacity(float64(p.opacity) / 100)
}

// Show 重建列表、定位到鼠标附近并弹出。
func (p *Panel) Show() {
	n := p.rebuild()
	if n == 0 {
		return // 无历史时不弹面板
	}

	// 主题/透明度跟随配置：即使是被配置文件或设置窗口改动的，弹出前也保持一致。
	// （这里只同步字段，真正的样式在 ShowAll 之后的 applyOpacity 里一次性落地，
	//  避免同一次弹出里重复重建 CSS。）
	if p.theme != p.cfg.Theme {
		p.theme = p.cfg.Theme
	}
	if want := config.ClampOpacity(p.cfg.PanelOpacity); p.opacity != want {
		p.opacity = want
	}
	if p.fontFam != p.cfg.PanelFontFamily {
		p.fontFam = p.cfg.PanelFontFamily
	}
	if want := config.ClampFontSize(p.cfg.PanelFontSize); p.fontSize != want {
		p.fontSize = want
	}

	// chrome 是行之外的固定开销：上下各 panelInset 的内容内缩 + 1px 描边 ×2。
	// 少算这段会让窗口比内容矮，最后一条被窗口边缘裁掉（滚动条接管）。
	height := n*p.rowHeight() + 2*panelInset + 4
	if height > p.cfg.PanelMaxHeight {
		height = p.cfg.PanelMaxHeight
	}
	p.win.SetDefaultSize(p.cfg.PanelWidth, height)

	// 跟随鼠标定位，并夹在屏幕范围内
	mx, my, sw, sh := 0, 0, 1920, 1080
	if p.pointer != nil {
		mx, my, sw, sh = p.pointer()
	}
	x := clamp(mx-p.cfg.PanelWidth/2, 0, maxInt(0, sw-p.cfg.PanelWidth))
	y := clamp(my-36, 0, maxInt(0, sh-height))
	p.win.Move(x, y)

	p.win.ShowAll()
	// ShowAll 之后窗口才真正 realize：这里补写一次不透明度，保证
	// “配置里的值 → X 窗口属性”这条链路每次弹出都成立（幂等）。
	p.applyOpacity()
	debugf("panel: shown n=%d opacity=%d%%", n, p.opacity)

	// 重置选中到最新条目；焦点交给窗口（键盘导航在窗口级处理）。
	p.sel = 0
	p.list.SelectRow(p.rows[0])
	glib.IdleAdd(func() bool {
		p.win.Present()
		p.win.GrabFocus()
		debugf("panel: present+grabfocus done")
		if p.OnShown != nil {
			p.OnShown()
		}
		return false
	})
}

// clearRows 销毁当前全部列表行并清空选中位置。
func (p *Panel) clearRows() {
	for _, r := range p.rows {
		p.list.Remove(r)
		r.Destroy()
	}
	// 必须逐个置 nil 再截断：`p.rows = p.rows[:0]` 只改长度，底层数组仍
	// 持有全部 *GtkListBoxRow 指针，Go 侧因此永远认为这些控件还活着，
	// 销毁掉的行既回收不了 C 内存、也回收不了包装对象（实测：面板隐藏后
	// 内存一点也不降，就是这个原因）。
	for i := range p.rows {
		p.rows[i] = nil
	}
	p.rows = p.rows[:0]
	p.sel = -1
}

// rebuild 重建全部列表行，返回条目数。
func (p *Panel) rebuild() int {
	p.clearRows()

	n := p.store.Len()
	for i := 0; i < n; i++ {
		e, ok := p.store.Get(i)
		if !ok {
			break
		}
		row := p.buildRow(e)
		p.list.Add(row)
		p.rows = append(p.rows, row)
	}
	p.list.ShowAll()
	return n
}

// buildRow 构造单条历史行：左侧缩略图/图标 + 右侧预览与元信息。
func (p *Panel) buildRow(e store.Entry) *gtk.ListBoxRow {
	row, _ := gtk.ListBoxRowNew()
	row.SetName("crow")

	box, _ := gtk.BoxNew(gtk.ORIENTATION_HORIZONTAL, 10)
	box.SetMarginStart(4)
	box.SetMarginEnd(4)
	box.SetMarginTop(4)
	box.SetMarginBottom(4)

	// 左侧：图片缩略图 / 文件图标 / 文本图标
	var lead gtk.IWidget
	switch e.Kind {
	case store.KindImage:
		lead = p.imageThumb(e)
	case store.KindFile:
		lead = p.fileIcon(e)
	}
	if lead == nil {
		lead = p.icon("text-x-generic")
	}
	if lead == nil {
		lead = p.icon("edit-paste")
	}
	if lead == nil {
		l, _ := gtk.LabelNew("·")
		lead = l
	}
	box.PackStart(lead, false, false, 0)

	// 右侧：预览文本 + 元信息
	vbox, _ := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 1)

	// 注意：样式必须用 **CSS class**（.crow-preview），不能用 SetName。
	// SetName 设的是 CSS 的 #id，而主题文件里写的是 .crow-preview（class），
	// 两者不匹配 → 规则静默失效，浅色皮肤下就出现“白底浅灰字”。
	preview, _ := gtk.LabelNew(p.previewText(e))
	if ctx, err := preview.GetStyleContext(); err == nil {
		ctx.AddClass("crow-preview")
	}
	preview.SetEllipsize(pango.ELLIPSIZE_END)
	preview.SetMaxWidthChars(72)
	preview.SetXAlign(0) // 左对齐
	preview.SetHExpand(true)
	vbox.PackStart(preview, true, true, 0)

	meta, _ := gtk.LabelNew(p.metaText(e))
	if ctx, err := meta.GetStyleContext(); err == nil {
		ctx.AddClass("crow-meta")
	}
	meta.SetXAlign(0)
	vbox.PackStart(meta, false, false, 0)

	box.PackStart(vbox, true, true, 0)
	row.Add(box)

	// 鼠标单击直接选中并粘贴（需求 4）。
	// 用 index 闭包捕获（不能用 GetIndex：列表重建会改变下标）。
	idx := -1
	row.Connect("button-press-event", func() bool {
		if idx < 0 {
			if cur := row.GetIndex(); cur >= 0 {
				idx = cur
			}
		}
		if idx >= 0 {
			p.pasteAsync(idx)
			return true
		}
		return false
	})
	return row
}

// imageThumb 加载图片条目的缩略图；失败返回 nil（由调用方兜底图标）。
// fileIcon 返回文件条目的前导图标：目录用文件夹图标，其余用普通文件图标。
func (p *Panel) fileIcon(e store.Entry) gtk.IWidget {
	if len(e.Files) == 1 {
		if st, err := os.Lstat(e.Files[0]); err == nil && st.IsDir() {
			return p.icon("folder")
		}
	}
	return p.icon("text-x-generic")
}

// filePreview 生成文件条目的预览：单文件显示文件名，多文件显示前两个 + 总数。
//
// 只显示文件名（basename）而不是完整路径：面板宽度有限，而列表里的路径
// 前缀往往大段相同，显示完整路径既挤掉真正有区分度的文件名，也让用户
// 误以为“粘的是路径文本”。完整路径在粘贴时由 fileclip 还原成 URI。
func filePreview(files []string) string {
	names := make([]string, 0, len(files))
	for _, p := range files {
		if base := filepath.Base(p); base != "" && base != string(filepath.Separator) {
			names = append(names, base)
		} else {
			names = append(names, p)
		}
	}
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	}
	head := strings.Join(names[:minInt(2, len(names))], "、")
	if len(names) > 2 {
		return fmt.Sprintf("%s 等 %d 个文件", head, len(names))
	}
	return head
}

func (p *Panel) imageThumb(e store.Entry) gtk.IWidget {
	path := p.store.ImagePath(e)
	if path == "" {
		return nil
	}
	thumb, err := gdk.PixbufNewFromFileAtScale(path, 32, 32, true)
	if err != nil {
		return nil
	}
	img, err := gtk.ImageNewFromPixbuf(thumb)
	if err != nil {
		releasePixbuf(thumb)
		return nil
	}
	// GtkImage 已经持有自己的引用，这里把我们这份立刻还掉：图片像素是整条
	// 记录里最大的一块内存，等 Go 的 finalizer 来回收太晚。
	releasePixbuf(thumb)
	return img
}

// releasePixbuf 立刻释放一份 Pixbuf 引用。
//
// 必须先撤销 gotk3 在构造时安装的 finalizer：否则 GC 之后它会对同一个
// 对象再 unref 一次，读到已释放内存里的“类型指针”直接 SIGSEGV
// （实测崩溃点在 g_object_unref → g_type_check_instance_is_fundamentally_a）。
func releasePixbuf(pix *gdk.Pixbuf) {
	if pix == nil || pix.Object == nil {
		return
	}
	runtime.SetFinalizer(pix, nil)
	pix.Unref()
}

func (p *Panel) icon(name string) gtk.IWidget {
	img, err := gtk.ImageNewFromIconName(name, gtk.ICON_SIZE_BUTTON)
	if err != nil {
		return nil
	}
	return img
}

// previewText 生成条目预览：换行折叠为空格，超长按字符截断。
//
// 只在“前 limit 个字符”上做替换，不对整段原文做 Replace：单条文本上限
// 512KB，面板每次重建都要为每条记录造一遍等长副本（200 条时是几十 MB 的
// 瞬时分配，且会把 Go 堆顶到两倍大小）。输出与“整段处理后截断”逐字节一致：
//
//   - 首尾空白先在原串上剥掉（Replace 只把空白映射成空白，先剥后剥等价）；
//   - 再逐字符映射，攒够 limit+1 个字符即可判定“需要省略号”，随即停止。
func (p *Panel) previewText(e store.Entry) string {
	switch e.Kind {
	case store.KindImage:
		return fmt.Sprintf("图片 %d × %d", e.W, e.H)
	case store.KindFile:
		return filePreview(e.Files)
	}
	limit := p.cfg.TextPreviewLen
	if limit <= 0 {
		limit = 160
	}

	s := e.Text
	start, end := 0, len(s)
	for start < end {
		r, sz := utf8.DecodeRuneInString(s[start:end])
		if !unicode.IsSpace(r) {
			break
		}
		start += sz
	}
	for end > start {
		r, sz := utf8.DecodeLastRuneInString(s[start:end])
		if !unicode.IsSpace(r) {
			break
		}
		end -= sz
	}
	if start == end {
		return ""
	}

	// 换行与制表符折叠为空格，便于单行预览（制表符按原行为展开成两个空格）。
	var b strings.Builder
	b.Grow(minInt(limit*4, end-start))
	count, overflow := 0, false
	for i := start; i < end && !overflow; {
		r, sz := utf8.DecodeRuneInString(s[i:end])
		i += sz
		switch r {
		case '\r':
			if i < end && s[i] == '\n' {
				i++ // \r\n 折叠成一个空格
			}
			b.WriteByte(' ')
			count++
		case '\n':
			b.WriteByte(' ')
			count++
		case '\t':
			b.WriteString("  ")
			count += 2
		default:
			b.WriteRune(r)
			count++
		}
		if count > limit {
			overflow = true
		}
	}

	out := b.String()
	if overflow {
		if rs := []rune(out); len(rs) > limit {
			out = string(rs[:limit])
		}
		return out + "…"
	}
	return out
}

// metaText 生成次行元信息：时间 + 类型/大小。
func (p *Panel) metaText(e store.Entry) string {
	ts := time.Unix(e.Ts, 0).Format("15:04")
	switch e.Kind {
	case store.KindImage:
		return fmt.Sprintf("%s · 图片", ts)
	case store.KindFile:
		return p.fileMeta(e, ts)
	}
	units := "字符"
	cnt := utf8.RuneCountInString(e.Text)
	if cnt > 4096 {
		return fmt.Sprintf("%s · 文本 %.1f KB", ts, float64(len(e.Text))/1024)
	}
	return fmt.Sprintf("%s · 文本 %d %s", ts, cnt, units)
}

// fileMeta 生成文件条目的次行信息：时间 + 类型/大小，路径失效时明确标注。
// 路径失效必须让用户看见：否则点了没反应会以为程序坏了。
func (p *Panel) fileMeta(e store.Entry, ts string) string {
	if len(e.Files) != 1 {
		return fmt.Sprintf("%s · 文件 %d 个", ts, len(e.Files))
	}
	st, err := os.Lstat(e.Files[0])
	if err != nil {
		return ts + " · 文件（已不存在）"
	}
	if st.IsDir() {
		return ts + " · 文件夹"
	}
	return fmt.Sprintf("%s · 文件 %s", ts, humanSize(st.Size()))
}

// humanSize 把字节数格式化成便于阅读的短字符串（1.2 MB）。
func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
