// Package ui —— settings.go 实现设置窗口。
//
// 各配置项及其在界面中的呈现与作用：
//
//  0. 面板不透明度（滑块 40–100%）
//     作用：拖动时即时预览，保存后持久化到 panel_opacity。
//  1. 面板字体（字体族下拉框 + 字号滑块 11–20px）
//     作用：面板里条目预览与时间信息的字体，解决“字太小看不清”。
//     切换/拖动即时预览（预览条同步换字体），保存后写入
//     panel_font_family / panel_font_size 并立即应用到真实面板。
//  2. 面板主题（下拉框：跟随系统 / 浅色 / 深色）
//     作用：历史面板的配色方案；“跟随系统”按桌面深浅色自动选择。
//     保存后立即换肤，无需重启。
//  3. 全局快捷键（录制式按钮）
//     作用：在任意应用中按下该组合键即可唤起/隐藏历史面板。
//     点击按钮进入录制状态，直接按下新组合键完成录入；
//     保存后立即解绑旧键、绑定新键；若组合被系统占用，
//     程序自动改用备选组合并把实际结果回显到按钮上。
//  4. 历史记录上限（数字选择框 10–1000）
//     作用：超过上限时自动淘汰最旧的条目（图片文件一并清理）。
//
// 保存 = 写入 ~/.config/clipstack/config.json 并即时生效。
package ui

import (
	"fmt"
	"math"
	"strings"

	"github.com/gotk3/gotk3/cairo"
	"github.com/gotk3/gotk3/gdk"
	"github.com/gotk3/gotk3/glib"
	"github.com/gotk3/gotk3/gtk"
	"github.com/gotk3/gotk3/pango"

	"clipstack/internal/config"
)

// SettingsWindow 设置窗口。
type SettingsWindow struct {
	cfg        *config.Config // 指向应用当前配置（读取展示初值）
	win        *gtk.Window
	theme      *gtk.ComboBoxText
	hotkeyBtn  *gtk.Button
	hotkey     string // 录制得到的组合（如 "Ctrl+Alt+V"）
	recording  bool   // 是否处于录制状态
	maxSpin    *gtk.SpinButton
	opacity    *gtk.Scale  // 面板不透明度滑块（40–100）
	opacityVal *gtk.Label  // 滑块右侧的百分比读数
	preview    *gtk.Widget // 预览条（与面板同源配色，随滑块变透明）
	// previewTheme / previewAlpha 是预览块 draw 回调的状态：
	// 主题决定底色（白/深灰），alpha 决定透出多少斜纹。
	previewTheme string
	previewAlpha float64
	status       *gtk.Label  // 快捷键绑定结果提示（冲突时由应用层回填）
	statusMsg    string      // 状态行文本；空串时整行隐藏，避免留白把下面的行顶开
	pointer      PointerFunc // 屏幕尺寸查询（居中定位用）
	onApply      func(config.Config)
	onOpacity    func(int)         // 拖动滑块时的实时预览（应用层直接改面板窗口）
	onFont       func(string, int) // 改字体时的实时预览（同上）

	// 字体相关控件与当前值。fontItems 与下拉框条目一一对应：
	// 第 0 项是空串（跟随系统），其余是字体族名。
	fontCombo   *gtk.ComboBoxText
	fontScale   *gtk.Scale
	fontSizeVal *gtk.Label
	fontItems   []string
	fontFamily  string
	fontSize    int
	// suspend 为真时忽略控件回调：取消/还原时批量改控件值，不能触发预览。
	suspend bool
}

// NewSettings 构建设置窗口。onApply 在点击“保存”时收到新配置。
func NewSettings(cfg *config.Config, pointer PointerFunc, onApply func(config.Config), onOpacity func(int), onFont func(string, int)) (*SettingsWindow, error) {
	win, err := gtk.WindowNew(gtk.WINDOW_TOPLEVEL)
	if err != nil {
		return nil, err
	}
	win.SetTitle("clipstack 设置")
	win.SetIconName(appIconName) // 与 .desktop / 托盘一致的图标
	win.SetResizable(false)
	win.SetDefaultSize(520, -1)

	s := &SettingsWindow{
		cfg:        cfg,
		win:        win,
		hotkey:     cfg.Hotkey,
		pointer:    pointer,
		onApply:    onApply,
		onOpacity:  onOpacity,
		onFont:     onFont,
		fontFamily: cfg.PanelFontFamily,
		fontSize:   config.ClampFontSize(cfg.PanelFontSize),
	}

	root, err := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 14)
	if err != nil {
		return nil, err
	}
	root.SetMarginTop(16)
	root.SetMarginBottom(16)
	root.SetMarginStart(16)
	root.SetMarginEnd(16)
	win.Add(root)

	// ---- 行 1：面板不透明度 ----
	// 控件 = 滑块 + 百分比读数 + 一块“和真实面板同源上色”的预览条：
	// 设置窗口有焦点时面板本身是隐藏的（失焦自动收起），没有预览条就
	// 只能“先保存、再唤面板、再回来调”，体验很差。
	opBox, err := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 6)
	if err != nil {
		return nil, err
	}
	slideRow, err := gtk.BoxNew(gtk.ORIENTATION_HORIZONTAL, 8)
	if err != nil {
		return nil, err
	}
	scale, err := gtk.ScaleNewWithRange(gtk.ORIENTATION_HORIZONTAL, 40, 100, 5)
	if err != nil {
		return nil, err
	}
	scale.SetSizeRequest(150, -1)
	scale.SetDrawValue(false) // 数字由右侧标签统一显示，避免重复
	scale.SetValue(float64(config.ClampOpacity(cfg.PanelOpacity)))
	scale.SetTooltipText("40%–100%，拖动即时生效")
	s.opacity = scale

	val, err := gtk.LabelNew(fmt.Sprintf("%d%%", config.ClampOpacity(cfg.PanelOpacity)))
	if err != nil {
		return nil, err
	}
	val.SetSizeRequest(38, -1)
	val.SetXAlign(1)
	s.opacityVal = val
	slideRow.PackStart(scale, false, false, 0)
	slideRow.PackStart(val, false, false, 0)

	preview := s.buildPreview()

	scale.Connect("value-changed", func() {
		pct := config.ClampOpacity(int(scale.GetValue() + 0.5))
		s.opacityVal.SetText(fmt.Sprintf("%d%%", pct))
		// 只重绘预览块的背景（斜纹 + 按 alpha 叠加的面板底色），
		// 文字始终实心；不重建 CSS，拖动才不会发涩。
		s.refreshPreview(s.previewTheme, float64(pct)/100)
		if s.onOpacity != nil {
			s.onOpacity(pct) // 真实面板也立即改（CSS alpha / 窗口属性）
		}
	})

	opBox.PackStart(slideRow, false, false, 0)
	opBox.PackStart(preview, false, false, 0)
	root.PackStart(s.row("面板不透明度", "拖动滑块即时生效：100% 完全不透明，数值越低面板越透。下方预览条与真实面板用的是同一份配色，可据此判断文字是否还看得清（建议 ≥60%）。", opBox), false, false, 0)

	// ---- 行 2：面板主题 ----
	themeCombo, err := gtk.ComboBoxTextNew()
	if err != nil {
		return nil, err
	}
	themeCombo.AppendText("跟随系统（自动深/浅色）")
	themeCombo.AppendText("浅色")
	themeCombo.AppendText("深色")
	switch cfg.Theme {
	case "light":
		themeCombo.SetActive(1)
	case "dark":
		themeCombo.SetActive(2)
	default:
		themeCombo.SetActive(0)
	}
	s.theme = themeCombo
	themeCombo.Connect("changed", func() {
		if s.suspend {
			return
		}
		// 预览条跟着换肤：否则切到深色皮肤后预览仍是浅色，参考价值就没了。
		// alpha 与字体都取当前控件值，换肤不会把已选的透明度/字体“重置”掉。
		s.applyPreviewFont(s.fontFamily, s.fontSize)
	})
	root.PackStart(s.row("面板主题", "历史面板的配色方案。“跟随系统”会按桌面深浅色主题自动选择，保存后立即换肤。", themeCombo), false, false, 0)

	// ---- 行 2：面板字体（字体族 + 字号）----
	// 为什么字体族和字号放在同一行：它们是同一件事（字够不够清楚），
	// 分开两行会让本来就偏长的设置窗口再长一截。
	fontBox, err := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 6)
	if err != nil {
		return nil, err
	}
	fontCombo, err := gtk.ComboBoxTextNew()
	if err != nil {
		return nil, err
	}
	// 第 0 项固定是“跟随系统”，并把解析出的实际字体名显示出来——
	// 否则用户只知道“系统默认”，不知道到底会渲染成哪种字。
	// 其余项只列出系统里确实装了的常用字体（CommonFontFamilies）。
	fontCombo.AppendText(fmt.Sprintf("系统默认（%s）", SystemFontFamily()))
	s.fontItems = []string{""}
	for _, fam := range CommonFontFamilies() {
		fontCombo.AppendText(fam)
		s.fontItems = append(s.fontItems, fam)
	}
	// 配置里的字体可能已被卸载：补到末尾如实回显，避免“下拉框显示系统默认、
	// 实际 CSS 里却是另一个字体名”的错位。
	if fam := strings.TrimSpace(cfg.PanelFontFamily); fam != "" && s.fontIndexOf(fam) < 0 {
		fontCombo.AppendText(fam)
		s.fontItems = append(s.fontItems, fam)
	}
	fontCombo.SetActive(s.fontIndexOf(cfg.PanelFontFamily))
	fontCombo.SetTooltipText("面板内文字使用的字体；“系统默认”跟随桌面字体设置")
	s.fontCombo = fontCombo

	sizeRow, err := gtk.BoxNew(gtk.ORIENTATION_HORIZONTAL, 8)
	if err != nil {
		return nil, err
	}
	fontScale, err := gtk.ScaleNewWithRange(gtk.ORIENTATION_HORIZONTAL, 11, 20, 1)
	if err != nil {
		return nil, err
	}
	fontScale.SetSizeRequest(120, -1)
	fontScale.SetDrawValue(false) // 数值由右侧标签显示，避免重复
	fontScale.SetValue(float64(config.ClampFontSize(cfg.PanelFontSize)))
	fontScale.SetTooltipText("11–20px，拖动即时预览；正文与时间信息相差 3px")
	s.fontScale = fontScale

	fontVal, err := gtk.LabelNew(fmt.Sprintf("%d px", config.ClampFontSize(cfg.PanelFontSize)))
	if err != nil {
		return nil, err
	}
	fontVal.SetSizeRequest(48, -1)
	fontVal.SetXAlign(1)
	s.fontSizeVal = fontVal
	sizeRow.PackStart(fontScale, false, false, 0)
	sizeRow.PackStart(fontVal, false, false, 0)

	// 改字体 → 预览条与真实面板同时变（浅色下立刻能看出“够不够清楚”）。
	applyFont := func() {
		if s.suspend {
			return // 取消/还原时批量写控件值，不应触发预览
		}
		s.fontFamily = s.pickedFontFamily()
		s.fontSize = config.ClampFontSize(int(fontScale.GetValue() + 0.5))
		s.fontSizeVal.SetText(fmt.Sprintf("%d px", s.fontSize))
		s.applyPreviewFont(s.fontFamily, s.fontSize)
		if s.onFont != nil {
			s.onFont(s.fontFamily, s.fontSize) // 真实面板：隐藏时只记字段，下次弹出生效
		}
	}
	fontCombo.Connect("changed", func() { applyFont() })
	fontScale.Connect("value-changed", func() { applyFont() })

	fontBox.PackStart(fontCombo, false, false, 0)
	fontBox.PackStart(sizeRow, false, false, 0)
	root.PackStart(s.row("面板字体", "面板内条目预览与时间信息所用字体。字号范围 11–20px，默认 14px（时间/类型信息自动小 3px 以保持层级）。拖动或切换时预览条立即变化，保存后立即应用到面板，与不透明度互不影响。", fontBox), false, false, 0)

	// ---- 行 2：全局快捷键 ----
	hotkeyBtn, err := gtk.ButtonNewWithLabel(cfg.Hotkey)
	if err != nil {
		return nil, err
	}
	hotkeyBtn.SetTooltipText("点击后按下新的组合键即可录入")
	s.hotkeyBtn = hotkeyBtn
	hotkeyBtn.Connect("clicked", func() {
		if s.recording {
			return
		}
		s.recording = true
		s.hotkeyBtn.SetLabel("按下新的组合键…（Esc 取消）")
	})
	root.PackStart(s.row("全局快捷键", "在任意应用中按下该组合键唤起/隐藏历史面板，默认 Super+V。点击右侧按钮后直接按下新组合键完成录入，保存后立即重新绑定。", hotkeyBtn), false, false, 0)

	// 绑定结果提示行（默认空，保存后由应用层写入成功/冲突原因）
	status, err := gtk.LabelNew("")
	if err != nil {
		return nil, err
	}
	status.SetXAlign(1)
	status.SetLineWrap(true)
	status.SetMaxWidthChars(52)
	status.SetName("settings-status")
	status.SetVisible(false) // 无提示时不留空行（见 SetHotkeyStatus）
	s.status = status
	root.PackStart(status, false, false, 0)

	// ---- 行 3：历史记录上限 ----
	spin, err := gtk.SpinButtonNewWithRange(10, 1000, 10)
	if err != nil {
		return nil, err
	}
	spin.SetValue(float64(cfg.MaxEntries))
	s.maxSpin = spin
	root.PackStart(s.row("历史记录上限", "历史列表最多保留的条目数，超出时自动淘汰最旧的条目（对应图片文件一并清理）。", spin), false, false, 0)

	// ---- 按钮行 ----
	btnRow, err := gtk.BoxNew(gtk.ORIENTATION_HORIZONTAL, 8)
	if err != nil {
		return nil, err
	}
	btnRow.SetHAlign(gtk.ALIGN_END)

	cancelBtn, err := gtk.ButtonNewWithLabel("取消")
	if err != nil {
		return nil, err
	}
	cancelBtn.Connect("clicked", func() {
		// 取消 = 丢弃全部预览（不透明度、字体、主题），还原成当前配置值
		s.resetStylePreview()
	})
	btnRow.PackStart(cancelBtn, false, false, 0)

	saveBtn, err := gtk.ButtonNewWithLabel("保存")
	if err != nil {
		return nil, err
	}
	saveBtn.SetName("save-btn") // 主题高亮
	saveBtn.Connect("clicked", func() { s.save() })
	btnRow.PackStart(saveBtn, false, false, 0)
	root.PackStart(btnRow, false, false, 0)

	// ---- 录制快捷键的按键捕获（窗口级） ----
	win.Connect("key-press-event", func(w *gtk.Window, e *gdk.Event) bool {
		if !s.recording {
			return false // 未录制：交给默认处理
		}
		return s.captureKey(e)
	})
	win.Connect("delete-event", func() bool {
		// 点窗口右上角关闭 = 取消未保存的预览（同“取消”按钮），
		// 并隐藏而不是销毁（窗口留作下次复用，避免 a.settings 变成悬空指针）。
		s.resetStylePreview()
		return true
	})
	win.Connect("focus-out-event", func() bool {
		if s.recording { // 录制中失焦 → 取消录制，避免卡在录制态
			s.recording = false
			s.hotkeyBtn.SetLabel(s.hotkey)
		}
		return false
	})

	// 注意：这里**不**调用 ApplyTheme。面板主题只作用于面板窗口；设置窗口
	// 始终跟随系统主题，否则深色桌面 + 浅色面板皮肤会出现浅底浅字不可读。
	// 唯一例外是不透明度预览条：它必须长得和面板一样才有参考价值。
	s.previewTheme = resolveTheme(cfg.Theme)
	s.previewAlpha = float64(config.ClampOpacity(cfg.PanelOpacity)) / 100
	ApplyPreviewTheme(win, cfg.Theme, s.previewAlpha,
		Font{Family: s.fontFamily, Size: s.fontSize}) // 颜色/字体/字号
	s.refreshPreview(s.previewTheme, s.previewAlpha) // 背景（斜纹 + alpha）
	if r, g, b := WidgetBG(s.preview); true {
		debugf("settings: 预览条配色 %s → 实测 bg=%.3f,%.3f,%.3f", cfg.Theme, r, g, b)
	}
	return s, nil
}

// buildPreview 构造不透明度预览条：配色取自面板皮肤（#opacity-preview），
// 只把整块 widget 的 opacity 设成滑块值，因此所见即所得。
//
// 用 GtkEventBox 而不是 GtkBox：GtkBox 是 windowless 容器，自身不绘制 CSS
// 背景（面板的白底其实来自 GtkWindow），套在 Box 上会得到“透明底 + 深色字”
// 这种既不像浅色也不像深色的怪东西。EventBox 有自己的 GdkWindow，
// 会老老实实按 CSS 画背景。
func (s *SettingsWindow) buildPreview() *gtk.Widget {
	eb, err := gtk.EventBoxNew()
	if err != nil {
		return nil
	}
	eb.SetName("opacity-preview")
	// 只固定宽度、高度交给内容：字号调到 20px 时两行文字会变高，
	// 写死 56 会把预览块撑裂（文字被裁）。
	eb.SetSizeRequest(210, -1)
	eb.SetHAlign(gtk.ALIGN_END)

	// 背景自己画：先铺一层“假桌面对”的灰斜纹，再按当前 alpha 叠上面板底色。
	// 这样预览块能真实反映“背景透明、文字实心”，且拖动时只需 QueueDraw，
	// 不用每帧重建 CSS。
	eb.Connect("draw", func(w *gtk.EventBox, cr *cairo.Context) bool {
		// 注意：gotk3 用反射注入回调参数，第一个参数必须是**具体类型**
		// （*gtk.EventBox），写成接口化的 *gtk.Widget 会在调用时 panic：
		// reflect.Value.Convert: value of type *gtk.EventBox cannot be converted ...
		s.drawPreviewBG(w.ToWidget(), cr)
		return false // 继续绘制子控件（label 始终实心）
	})

	inner, _ := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 2)
	inner.SetMarginTop(7)
	inner.SetMarginBottom(7)
	inner.SetMarginStart(10)
	inner.SetMarginEnd(10)

	line, _ := gtk.LabelNew("这是一条历史记录")
	line.SetXAlign(0)
	line.SetEllipsize(pango.ELLIPSIZE_END)
	if ctx, err := line.GetStyleContext(); err == nil {
		ctx.AddClass("crow-preview")
	}
	inner.PackStart(line, false, false, 0)

	meta, _ := gtk.LabelNew("16:20 · 文本 20 字符")
	meta.SetXAlign(0)
	if ctx, err := meta.GetStyleContext(); err == nil {
		ctx.AddClass("crow-meta")
	}
	inner.PackStart(meta, false, false, 0)

	eb.Add(inner)
	s.preview = eb.ToWidget()
	return eb.ToWidget()
}

// drawPreviewBG 画预览块的背景：灰斜纹（模拟桌面）+ 按 alpha 叠加的面板底色。
// 文字由子 label 用自己的 CSS 颜色绘制，始终保持实心。
//
// 圆角也在这里画：真实面板是 panelRadius 的圆角，预览若画成方块就失去了
// 参考意义。做法是整块按“面板圆角 + 2px”的外圆角铺斜纹（当作桌面），
// 再在内缩 3px 处叠一块 panelRadius 圆角的面板底色——两者之间露出的
// 那圈斜纹就是“面板之外”，一眼能看出圆角与半透明两个效果。
func (s *SettingsWindow) drawPreviewBG(w *gtk.Widget, cr *cairo.Context) {
	alloc := w.GetAllocation()
	width, height := float64(alloc.GetWidth()), float64(alloc.GetHeight())
	if width <= 0 || height <= 0 {
		return
	}
	const inset = 3.0
	const outer = panelRadius + 2

	// 0) 整块裁成外圆角：预览块本身也是圆角卡片，不会在设置窗口里露出直角。
	roundRectPath(cr, 0, 0, width, height, outer)
	cr.Clip()

	// 1) 假桌面：中性灰底 + 45° 浅色斜纹，任何主题下都能看出“透了多少”。
	cr.SetSourceRGB(0.60, 0.63, 0.67)
	cr.Rectangle(0, 0, width, height)
	cr.Fill()
	cr.SetSourceRGBA(1, 1, 1, 0.32)
	cr.SetLineWidth(9)
	for x := -height; x < width; x += 18 {
		cr.MoveTo(x, height)
		cr.LineTo(x+height, 0)
		cr.Stroke()
		cr.NewPath()
	}

	// 2) 面板底色按 alpha 叠加：alpha=1 时完全盖住斜纹，alpha 越小透得越多。
	//    内缩一圈 + 圆形边框，与真实面板的 1px 描边对应。
	r, g, b := panelBGColor(s.previewTheme)
	roundRectPath(cr, inset, inset, width-2*inset, height-2*inset, panelRadius)
	cr.SetSourceRGBA(r, g, b, s.previewAlpha)
	cr.FillPreserve()
	cr.SetLineWidth(1)
	if s.previewTheme == "dark" {
		cr.SetSourceRGBA(1, 1, 1, 0.12)
	} else {
		cr.SetSourceRGBA(0, 0, 0, 0.12)
	}
	cr.Stroke()
	cr.ResetClip()
}

// roundRectPath 在 cairo 上下文里构造一条圆角矩形子路径（不填充）。
// GTK3 的 cairo 绑定没有现成的圆角矩形（也没有 new_sub_path），
// 这里先 NewPath 清空路径，再用四段 Arc 拼出四个圆角——每段 Arc 的
// 起点与上一段的终点之间由 cairo 自动补直线，正好是圆角矩形的四条边。
func roundRectPath(cr *cairo.Context, x, y, w, h, r float64) {
	if r <= 0 {
		cr.NewPath()
		cr.Rectangle(x, y, w, h)
		return
	}
	if w < 2*r {
		r = w / 2
	}
	if h < 2*r {
		r = h / 2
	}
	cr.NewPath()
	cr.Arc(x+w-r, y+r, r, -math.Pi/2, 0)
	cr.Arc(x+w-r, y+h-r, r, 0, math.Pi/2)
	cr.Arc(x+r, y+h-r, r, math.Pi/2, math.Pi)
	cr.Arc(x+r, y+r, r, math.Pi, 3*math.Pi/2)
	cr.ClosePath()
}

// panelBGColor 返回面板皮肤的不透明底色（与 cssLight/cssDark 保持一致）。
func panelBGColor(theme string) (r, g, b float64) {
	if theme == "dark" {
		return 36 / 255.0, 40 / 255.0, 47 / 255.0
	}
	return 1, 1, 1
}

// refreshPreview 更新预览块底色（不需要重建 CSS：文字颜色没变）。
func (s *SettingsWindow) refreshPreview(theme string, alpha float64) {
	s.previewTheme = theme
	s.previewAlpha = alpha
	if s.preview != nil {
		s.preview.QueueDraw()
	}
}

// fontIndexOf 返回字体在当前下拉框条目中的下标（0 = 跟随系统）。
func (s *SettingsWindow) fontIndexOf(family string) int {
	family = strings.TrimSpace(family)
	for i, f := range s.fontItems {
		if f == family {
			return i
		}
	}
	return 0
}

// pickedFontFamily 返回下拉框当前选中的字体族（空串 = 跟随系统）。
func (s *SettingsWindow) pickedFontFamily() string {
	i := s.fontCombo.GetActive()
	if i < 0 || i >= len(s.fontItems) {
		return ""
	}
	return s.fontItems[i]
}

// applyPreviewFont 按当前主题/透明度/字体重建预览块的 CSS：
// 文字颜色、字体族、字号与真实面板完全同源，拖动滑块时看到的
// 就是最终效果。只改背景时走 refreshPreview（不重建 CSS）。
func (s *SettingsWindow) applyPreviewFont(family string, size int) {
	alpha := float64(config.ClampOpacity(int(s.opacity.GetValue()+0.5))) / 100
	s.previewTheme = resolveTheme(s.pickedTheme())
	s.previewAlpha = alpha
	ApplyPreviewTheme(s.win, s.pickedTheme(), alpha, Font{Family: family, Size: size})
	s.refreshPreview(s.previewTheme, alpha)
}

// resetStylePreview 丢弃未保存的预览：控件值、预览块、真实面板一起
// 还原到配置文件里的值，然后隐藏窗口。
//
// suspend 必须有：SetValue/SetActive 会触发 value-changed/changed，
// 若不屏蔽就会在还原过程中把“预览”又刷成中间状态。
func (s *SettingsWindow) resetStylePreview() {
	s.suspend = true
	s.opacity.SetValue(float64(config.ClampOpacity(s.cfg.PanelOpacity)))
	s.fontScale.SetValue(float64(config.ClampFontSize(s.cfg.PanelFontSize)))
	s.fontCombo.SetActive(s.fontIndexOf(s.cfg.PanelFontFamily))
	switch s.cfg.Theme {
	case "light":
		s.theme.SetActive(1)
	case "dark":
		s.theme.SetActive(2)
	default:
		s.theme.SetActive(0)
	}
	s.suspend = false

	s.fontFamily = s.cfg.PanelFontFamily
	s.fontSize = config.ClampFontSize(s.cfg.PanelFontSize)
	s.fontSizeVal.SetText(fmt.Sprintf("%d px", s.fontSize))
	s.applyPreviewFont(s.fontFamily, s.fontSize)
	if s.onOpacity != nil {
		s.onOpacity(config.ClampOpacity(s.cfg.PanelOpacity))
	}
	if s.onFont != nil {
		s.onFont(s.fontFamily, s.fontSize)
	}
	s.win.Hide()
}

// pickedTheme 返回下拉框当前选中的主题值。
func (s *SettingsWindow) pickedTheme() string {
	switch s.theme.GetActive() {
	case 1:
		return "light"
	case 2:
		return "dark"
	}
	return "auto"
}

// row 构造一行设置项：左侧 标题+说明，右侧 控件。
func (s *SettingsWindow) row(title, desc string, control gtk.IWidget) gtk.IWidget {
	hbox, _ := gtk.BoxNew(gtk.ORIENTATION_HORIZONTAL, 16)
	vbox, _ := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 3)

	t, _ := gtk.LabelNew(title)
	t.SetXAlign(0)
	t.SetName("settings-title")
	vbox.PackStart(t, false, false, 0)

	d, _ := gtk.LabelNew(desc)
	d.SetXAlign(0)
	d.SetName("settings-desc")
	d.SetLineWrap(true)
	d.SetMaxWidthChars(52)
	vbox.PackStart(d, false, false, 0)

	hbox.PackStart(vbox, true, true, 0)
	if w, ok := control.(*gtk.Widget); ok {
		w.SetHAlign(gtk.ALIGN_END)
	} else if w, ok := control.(interface{ ToWidget() *gtk.Widget }); ok {
		w.ToWidget().SetHAlign(gtk.ALIGN_END)
	}
	hbox.PackStart(control, false, false, 0)
	return hbox
}

// captureKey 录制全局快捷键：捕获“修饰键 + 主键”。
func (s *SettingsWindow) captureKey(e *gdk.Event) bool {
	ke := gdk.EventKeyNewFromEvent(e)
	if ke == nil {
		return true
	}
	kv := ke.KeyVal()
	// 纯修饰键按下时继续等待主键
	if isModifierKey(kv) {
		return true
	}
	if kv == keyEscape { // Esc 取消录制
		s.recording = false
		s.hotkeyBtn.SetLabel(s.hotkey)
		return true
	}

	main, ok := mainKeyString(kv)
	if !ok {
		return true // 不接受的主键（方向键、功能符号等）：继续等待
	}
	var parts []string
	st := ke.State()
	if st&maskCtrl != 0 {
		parts = append(parts, "Ctrl")
	}
	if st&maskShift != 0 {
		parts = append(parts, "Shift")
	}
	if st&maskAlt != 0 {
		parts = append(parts, "Alt")
	}
	if st&maskSuper != 0 {
		parts = append(parts, "Super")
	}
	if len(parts) == 0 {
		// 必须带修饰键：单键作为全局快捷键会干扰正常输入
		s.hotkeyBtn.SetLabel("需包含 Ctrl/Alt/Shift/Super，请重按")
		return true
	}
	parts = append(parts, main)
	s.hotkey = strings.Join(parts, "+")
	s.recording = false
	s.hotkeyBtn.SetLabel(s.hotkey)
	return true
}

// mainKeyString 把按键转成配置字符串里的主键部分（字母/数字/F 键）。
func mainKeyString(kv uint) (string, bool) {
	// F1–F24：keysym 0xffbe 起
	if kv >= 0xffbe && kv <= 0xffd5 {
		return fmt.Sprintf("F%d", kv-0xffbd), true
	}
	r := gdk.KeyvalToUnicode(kv)
	if r == 0 {
		return "", false
	}
	c := string(r)
	switch {
	case c >= "a" && c <= "z":
		return c, true // ParseHotkey 约定小写字母
	case c >= "A" && c <= "Z":
		return strings.ToLower(c), true
	case c >= "0" && c <= "9":
		return c, true
	}
	return "", false
}

// isModifierKey 判断是否为修饰键本身（Shift/Ctrl/Alt/Super/Meta/Hyper 及锁键）。
func isModifierKey(kv uint) bool {
	switch kv {
	case keyShiftL, keyShiftR, keyCtrlL, keyCtrlR,
		keyAltL, keyAltR, keySuperL, keySuperR,
		keyMetaL, keyMetaR, keyHyperL, keyHyperR,
		keyCapsLock, keyNumLock, keyScrollLock,
		keyISOLevel2Latch, keyISOLevel3Shift, keyISOLevel5Shift:
		return true
	}
	return false
}

// save 收集界面值并回调 onApply（app 负责持久化与即时生效）。
func (s *SettingsWindow) save() {
	theme := s.pickedTheme()
	// 以当前配置为基底，只覆盖界面上的三项。
	// 早期实现直接构造 config.Config{三个字段}，导致 panel_width /
	// panel_max_height / paste_delay_ms / text_preview_len / max_text_bytes
	// 全部被写成 0：粘贴延迟变 0（Ctrl+V 抢在剪贴板所有权转移前发出）、
	// 预览长度为 0（行内预览空白）、面板宽度 0（面板被挤成窄条）。
	nc := *s.cfg
	nc.Theme = theme
	nc.Hotkey = s.hotkey
	nc.HotkeyCustom = true // 用户显式选择过，之后不再被默认值覆盖
	nc.MaxEntries = int(s.maxSpin.GetValue())
	nc.PanelOpacity = config.ClampOpacity(int(s.opacity.GetValue() + 0.5))
	nc.PanelFontFamily = s.pickedFontFamily()
	nc.PanelFontSize = config.ClampFontSize(int(s.fontScale.GetValue() + 0.5))
	if s.onApply != nil {
		s.onApply(nc)
	}
	s.win.Hide()
}

// Show 显示设置窗口（居中定位）。
func (s *SettingsWindow) Show() {
	s.win.ShowAll()
	// ShowAll 会把显式隐藏的子控件也显示出来：状态行没有内容时重新收起，
	// 否则空 label 仍占一行高度，把“历史记录上限”往下顶出明显的空隙。
	if s.statusMsg == "" && s.status != nil {
		s.status.SetVisible(false)
	}
	s.win.Present()
	// 布局完成后移到屏幕中央（否则 WM 会把无用户时间戳的窗口摆在左上角）
	glib.TimeoutAdd(30, func() bool {
		w := s.win.GetAllocatedWidth()
		h := s.win.GetAllocatedHeight()
		if w <= 1 || h <= 1 {
			return true // 布局未完成，下一帧重试
		}
		_, _, sw, sh := 0, 0, 1920, 1080
		if s.pointer != nil {
			_, _, sw, sh = s.pointer()
		}
		s.win.Move(maxInt(0, (sw-w)/2), maxInt(0, (sh-h)/3))
		return false
	})
}

// Present 把已打开的设置窗口提到前台。
func (s *SettingsWindow) Present() {
	s.win.Present()
}

// Hidden 窗口当前是否处于隐藏状态（决定复用还是重建）。
func (s *SettingsWindow) Hidden() bool {
	return !s.win.GetVisible()
}

// SetHotkeyStatus 显示快捷键绑定结果（成功清空，失败显示原因）。
//
// 空串表示“没有要说的”：整行隐藏而不是显示一个空 label —— 空 label 仍
// 请求一行高度，会在快捷键行与下一行之间留出一条看得见的空档。
func (s *SettingsWindow) SetHotkeyStatus(msg string) {
	if s.status == nil {
		return
	}
	s.statusMsg = msg
	s.status.SetText(msg)
	s.status.SetVisible(msg != "")
}

// SetHotkeyLabel 回显实际绑定的快捷键。
func (s *SettingsWindow) SetHotkeyLabel(h string) {
	s.hotkey = h
	if !s.recording {
		s.hotkeyBtn.SetLabel(h)
	}
}
