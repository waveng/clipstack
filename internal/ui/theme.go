// theme.go 提供面板主题：浅色 / 深色 / auto（跟随 GTK 主题明暗）。
// 通过 GTK3 CssProvider 注入窗口级样式，避免触碰全局主题。
package ui

/*
#cgo pkg-config: gtk+-3.0
#include <gtk/gtk.h>
#include <pango/pangocairo.h>
#pragma GCC diagnostic ignored "-Wdeprecated-declarations"

// cs_list_font_families 返回已安装字体族名。
// 用 GPtrArray + 三个访问函数而不是回调：cgo 不允许把 Go 函数指针交给 C，
// 而本文件没有 //export（有 //export 时 preamble 里不能放函数定义）。
static GPtrArray* cs_list_font_families(void) {
	PangoFontMap* fm = pango_cairo_font_map_get_default();
	if (!fm) return NULL;
	PangoFontFamily** fams = NULL;
	int n = 0;
	pango_font_map_list_families(fm, &fams, &n);
	GPtrArray* out = g_ptr_array_new_with_free_func(g_free);
	for (int i = 0; i < n; i++) {
		const char* nm = pango_font_family_get_name(fams[i]);
		if (nm && nm[0]) g_ptr_array_add(out, g_strdup(nm));
	}
	g_free(fams);
	return out;
}
static guint cs_ptr_array_len(GPtrArray* a) { return a ? a->len : 0; }
static const char* cs_ptr_array_get(GPtrArray* a, guint i) {
	return (a && i < a->len) ? (const char*)g_ptr_array_index(a, i) : NULL;
}
static void cs_ptr_array_free(GPtrArray* a) { if (a) g_ptr_array_free(a, TRUE); }

// panelBG 读取 widget 当前生效的背景色（GTK 计算后的结果），
// 用于调试“改了主题但画面没变”这类问题。
static void panelBG(unsigned long w, double* r, double* g, double* b) {
	GtkStyleContext* c = gtk_widget_get_style_context((GtkWidget*)w);
	GdkRGBA v = {0, 0, 0, 0};
	gtk_style_context_get_background_color(c, GTK_STATE_FLAG_NORMAL, &v);
	*r = v.red; *g = v.green; *b = v.blue;
}
*/
import "C"

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/gotk3/gotk3/gdk"
	"github.com/gotk3/gotk3/gtk"
)

// 面板几何：圆角半径与内容内缩量（单位 px，全部由 CSS 占位符注入）。
//
// 为什么行必须内缩：圆角只画在窗口自己身上，条目行的背景（悬停/选中）是
// 矩形，画在窗口之上、不受窗口圆角裁剪（GTK3 不会把子控件裁到父级
// border-radius 里）。行若贴边，第一行的直角就会从窗口圆角处“露头”。
// 内缩量需满足 inset ≥ r×(1−1/√2) ≈ 0.29r：r=12 时约 3.5px，取 6px 留一倍余量。
//
// 行自己再补 rowRadius 圆角，与外框同心（12−6=6），选中块看起来像
// 一块浮在面板里的圆角卡片，而不是切掉一角的方块。
const (
	panelRadius = 12
	panelInset  = 6
	rowRadius   = 6
)

const cssLight = `
/* 浅色方案：纯白底 + 近黑字，靠“灰阶”区分层级而不是靠彩色。
   对比度（WCAG 2.1，相对亮度计算）：
     #1a1a1a on #ffffff ≈ 17.4:1   （正文，AAA）
     #5f6672 on #ffffff ≈  5.8:1   （次要信息，AA 小字）
     #000000 on #e2e2e2 ≈ 17.0:1   （选中行正文）
   hover/selected 都用中性灰：选中是“浅灰块”，不引入蓝色以免与桌面主题撞色，
   也让浅色/深色两套皮肤在结构上保持一致（只有明暗不同）。 */
#clipstack-panel {
	/* 背景 alpha 由 cssFor() 注入：<1 时背景半透明、文字保持实心（玻璃模式），
	   =1 时与原先的实心白底完全一致。 */
	background-color: rgba(255, 255, 255, __PANEL_ALPHA__);
	/* GTK3.20 起主题常用 background-image 渐变画底色，只设 background-color
	   会被渐变盖住：实测窗口的计算色已是纯白，屏幕上却是 Mint-Y-Dark 的深灰。
	   必须同时把 background-image 关掉。 */
	background-image: none;
	border: 1px solid rgba(0, 0, 0, 0.12);
	/* 圆角：GTK3 画背景时会按 border-radius 裁剪，四角之外保持透明
	   （窗口是 RGBA visual，透明像素直接交给合成器 → 真正的圆角，
	   不是拿底色“假装”切角）。 */
	border-radius: __PANEL_RADIUS__px;
}
#clipstack-panel row {
	padding: 5px 10px;
	margin: 1px 3px;
	background-color: transparent;
	background-image: none;
	/* 不再画行分隔线：GTK 会把 border-bottom 沿圆角路径整圈描一遍，
	   行看起来像“带边框的卡片”，与面板圆角叠在一起是双重描边。
	   改由行间距 + 悬停/选中底色区分条目。 */
	border: none;
	border-radius: __ROW_RADIUS__px;
	outline: none;
}
#clipstack-panel row:hover {
	background-color: rgba(0, 0, 0, 0.05);
	background-image: none;
}
#clipstack-panel row:selected {
	background-color: rgba(0, 0, 0, 0.10);
	background-image: none;
}
#clipstack-panel .crow-preview {
	color: #1a1a1a;
	font-size: __PREVIEW_PX__px;
}
#clipstack-panel row:selected .crow-preview {
	color: #000000;
}
#clipstack-panel .crow-meta {
	color: #5f6672;
	font-size: __META_PX__px;
}
#clipstack-panel row:selected .crow-meta {
	color: #3a3d42;
}
/* 面板内部还有一层 GtkScrolledWindow → GtkViewport，它们由桌面主题上色
   （Mint-Y-Dark 下是深灰），会把窗口的浅色底整个盖住。这里一并置为透明，
   让底色只由 #clipstack-panel 决定。 */
#clipstack-panel scrolledwindow {
	/* 内容整体内缩，让条目行的矩形背景落进窗口圆角以内（见 panelRadius 处的说明） */
	margin: __PANEL_INSET__px;
}
#clipstack-panel scrolledwindow,
#clipstack-panel viewport,
#clipstack-panel list {
	background-color: transparent;
	background-image: none;
	border: none;
}
`

const cssDark = `
#clipstack-panel {
	background-color: rgba(36, 40, 47, __PANEL_ALPHA__);
	background-image: none;
	border: 1px solid rgba(255, 255, 255, 0.12);
	border-radius: __PANEL_RADIUS__px;
}
#clipstack-panel row {
	padding: 5px 10px;
	margin: 1px 3px;
	background-color: transparent;
	background-image: none;
	border: none;
	border-radius: __ROW_RADIUS__px;
	outline: none;
}
#clipstack-panel row:hover {
	background-color: rgba(255, 255, 255, 0.06);
	background-image: none;
}
#clipstack-panel row:selected {
	background-color: rgba(47, 91, 183, 0.85);
	background-image: none;
}
#clipstack-panel .crow-preview {
	color: #dfe3ea;
	font-size: __PREVIEW_PX__px;
}
#clipstack-panel row:selected .crow-preview {
	color: #ffffff;
}
#clipstack-panel .crow-meta {
	color: #868e9b;
	font-size: __META_PX__px;
}
#clipstack-panel row:selected .crow-meta {
	color: #c2cdf2;
}
/* 面板内部还有一层 GtkScrolledWindow → GtkViewport，它们由桌面主题上色
   （Mint-Y-Dark 下是深灰），会把窗口的浅色底整个盖住。这里一并置为透明，
   让底色只由 #clipstack-panel 决定。 */
#clipstack-panel scrolledwindow {
	/* 内容整体内缩，让条目行的矩形背景落进窗口圆角以内（见 panelRadius 处的说明） */
	margin: __PANEL_INSET__px;
}
#clipstack-panel scrolledwindow,
#clipstack-panel viewport,
#clipstack-panel list {
	background-color: transparent;
	background-image: none;
	border: none;
}
`

// cssScrollbar 统一滚动条外观：只留一根半透明圆角滑块，槽/底/边框/阴影全部清空。
//
// 为什么必须显式清 border：Mint-Y（以及 Adwaita）给“贴在某一侧”的滚动条单独
// 画了一条 1px 分隔线——
//
//	scrollbar.right { border-left: 1px solid #292929; }
//
// 在浅色半透明面板上它就是一根扎眼的黑竖线；而且滚动条默认是 overlay 指示器，
// 不悬停时整体 opacity 0.4、`:not(.hovering)` 里还把 border-color 设成透明，
// 鼠标移上去才提到 opacity 0.99 —— 于是现象看起来是“鼠标移到滚动条上才冒出黑线”。
// 只把 background 置透明是不够的，边框照样画。
const cssScrollbar = `
#clipstack-panel scrollbar,
#clipstack-panel scrollbar.vertical,
#clipstack-panel scrollbar.horizontal,
#clipstack-panel scrollbar.left,
#clipstack-panel scrollbar.right,
#clipstack-panel scrollbar.top,
#clipstack-panel scrollbar.bottom,
#clipstack-panel scrollbar.overlay-indicator {
	background-color: transparent;
	background-image: none;
	border: none;
	box-shadow: none;
}
#clipstack-panel scrollbar trough {
	background-color: transparent;
	background-image: none;
	border: none;
	box-shadow: none;
}
/* 滑块：主题默认是「6px 内容 + 4px 透明边框 + margin:-1px」，换算下来滑块会顶到
   面板边缘、甚至压到 1px 外框上。改成 margin:0 + border:none 收进内容区，
   宽度固定 6px、最小高度 36px，悬停/拖动只加深颜色，不改变尺寸与形状。 */
#clipstack-panel scrollbar slider {
	min-width: 6px;
	min-height: 36px;
	margin: 0;
	padding: 0;
	border: none;
	box-shadow: none;
	background-image: none;
	background-color: rgba(__SBAR_RGB__, 0.28);
	border-radius: 3px;
}
#clipstack-panel scrollbar slider:hover {
	background-color: rgba(__SBAR_RGB__, 0.42);
}
#clipstack-panel scrollbar slider:hover:active {
	background-color: rgba(__SBAR_RGB__, 0.55);
}
`

// 每个窗口只保留**一个** provider，换肤时原地重载它的样式表。
//
// 为什么不是“建新的 + RemoveProvider 旧的”：GTK 释放旧 provider 之后，
// Go 侧还持有它的包装对象，等 GC 跑到 finalizer 就会再 unref 一次已经
// 释放的 GObject。实测在 200 条历史 + 反复弹出面板时必崩（SIGSEGV 落在
// g_object_unref）。原地 LoadFromData 既绕开了这个引用计数陷阱，也省掉
// 每次弹出都重新解析一遍 CSS 的开销。
//
// 只“追加”AddProvider 同样不行：同一窗口挂多份同优先级（APPLICATION）
// provider 时，最终生效的是哪一份不由调用顺序可靠决定，实测会出现旧样式
// 继续生效——表现为“设置里改了主题、面板没变，重启后才生效”。
var (
	themeMu   sync.Mutex
	providers = map[*gtk.Window]*gtk.CssProvider{}
	lastCSS   = map[*gtk.Window]string{}
)

// installCSS 是换肤的唯一入口：同一窗口只保留一份 provider，
// 挂新的之前先摘掉旧的（见上面 providers 的注释）。
//
// 必须用 **screen 级** provider，不能用窗口自己的 style context：
// gtk_style_context_add_provider() 的语义是“只影响该 widget 自己”，
// 不会传递给子控件（GTK3 文档原话：“only affects the style of the widget
// to which context belongs”）。早先版本挂在窗口 context 上，结果只有
// `#clipstack-panel { background-color }` 这条窗口级声明生效，
// `#clipstack-panel row:selected`、`.crow-preview { color }` 这些
// 子控件规则全部没命中——面板底色变了、字色却还是桌面主题的浅灰，
// 于是浅色皮肤出现“白底浅灰字”。这个坑用 tools/bgtest 实测确认：
//
//	window context : GtkBox #probe-box bg = 0,0,0（未命中）
//	screen context : GtkBox #probe-box bg = 1,0,0（命中）
//
// 选择器都带 #clipstack-panel / #opacity-preview 前缀，作用域仍然只有
// 这两块地方，不会污染别的程序。
func installCSS(win *gtk.Window, css string) (replaced bool, err error) {
	themeMu.Lock()
	prov := providers[win]
	unchanged := lastCSS[win] == css
	themeMu.Unlock()

	// 已有 provider：原地重载样式表。参数没变时直接返回，连解析都省掉
	// （面板每次弹出都会走一遍换肤，绝大多数情况 CSS 完全一样）。
	if prov != nil {
		if unchanged {
			return true, nil
		}
		if err := prov.LoadFromData(css); err != nil {
			return true, err
		}
		themeMu.Lock()
		lastCSS[win] = css
		themeMu.Unlock()
		win.QueueDraw()
		return true, nil
	}

	p, err := gtk.CssProviderNew()
	if err != nil {
		return false, err
	}
	if err := p.LoadFromData(css); err != nil {
		return false, err
	}
	scr, err := gdk.ScreenGetDefault()
	if err != nil {
		return false, err
	}
	gtk.AddProviderForScreen(scr, p, uint(gtk.STYLE_PROVIDER_PRIORITY_APPLICATION))
	themeMu.Lock()
	providers[win] = p
	lastCSS[win] = css
	themeMu.Unlock()
	win.QueueDraw() // 让已显示的窗口立刻重绘，而不是等下一次 expose
	return false, nil
}

// ApplyTheme 把主题样式注入窗口（可重复调用，幂等换肤）。
// theme: "light" | "dark" | "auto"（默认按 auto 处理）。
func ApplyTheme(win *gtk.Window, theme string) {
	ApplyThemeAlpha(win, theme, 1)
}

// Font 描述面板字体。Family 为空串表示跟随系统默认字体
// （由 SystemFontFamily 按 gtk-font-name 解析），Size 为正文 px。
type Font struct {
	Family string
	Size   int
}

// previewSize 返回正文（条目预览）字号，非法值回退默认 14。
func (f Font) previewSize() int {
	if f.Size <= 0 {
		return 14
	}
	return f.Size
}

// metaSize 返回次要信息（时间/类型）字号：比正文小 3px，最低 9px。
// 保持 3px 差是为了让“标题大、附属信息小”的层级在 11px 时也成立。
func (f Font) metaSize() int {
	s := f.previewSize() - 3
	if s < 9 {
		s = 9
	}
	return s
}

// ApplyThemeAlpha 是带背景不透明度的换肤入口：alpha ∈ [0.4, 1]，只影响
// **面板背景**（CSS rgba），文字/图标始终实心。调用前窗口必须已经设置
// RGBA visual（见 SetupGlassWindow），否则半透明底色会被压成深色。
//
// 字体用默认值（跟随系统、14px），需要自定义字体的调用方用 ApplyThemeStyle。
func ApplyThemeAlpha(win *gtk.Window, theme string, alpha float64) {
	ApplyThemeStyle(win, theme, alpha, Font{})
}

// ApplyThemeStyle 是完整的换肤入口：主题 + 背景 alpha + 字体。
func ApplyThemeStyle(win *gtk.Window, theme string, alpha float64, font Font) {
	if win == nil {
		return
	}
	if alpha < 0.2 || alpha > 1 {
		alpha = 1
	}
	resolved := resolveTheme(theme)
	replaced, err := installCSS(win, cssFor(resolved, alpha, font))
	if err != nil {
		debugf("theme: 应用 %q 失败: %v", theme, err)
		return
	}
	var r, g, b C.double
	C.panelBG(C.ulong(win.Native()), &r, &g, &b)
	debugf("theme: 应用 %q → %s alpha=%.2f font=%q/%dpx（替换旧 provider=%v，实测 bg=%.3f,%.3f,%.3f）",
		theme, resolved, alpha, font.Family, font.previewSize(), replaced, float64(r), float64(g), float64(b))
}

// ApplyPreviewTheme 给设置窗口里的“不透明度预览块”上色。
//
// 做法是把面板皮肤那份 CSS 的根选择器 #clipstack-panel 换成 #opacity-preview
// 再注入设置窗口——颜色、字号、选中态与真实面板完全同源，不会出现
// “预览是一个样、实际是另一个样”的分裂。
func ApplyPreviewTheme(win *gtk.Window, theme string, alpha float64, font Font) {
	if win == nil {
		return
	}
	if alpha < 0.2 || alpha > 1 {
		alpha = 1
	}
	css := strings.Replace(cssFor(resolveTheme(theme), alpha, font), "#clipstack-panel", "#opacity-preview", -1)
	// 预览块下面垫一层斜纹“假桌面”：否则预览块背后是设置窗口的底色，
	// 半透明底叠纯色底看不出任何变化，预览就失去意义了。
	css += cssPreviewMat
	if _, err := installCSS(win, css); err != nil {
		debugf("theme: 预览块上色失败: %v", err)
	}
}

// cssPreviewMat 预览条的收尾规则：背景交给 preview 的 draw 回调自己画
// （条纹"假桌面" + 按 alpha 叠加的面板底色），CSS 只负责文字颜色与圆角。
//
// 为什么不能靠 CSS 的 rgba 背景：预览块是 GtkEventBox，有独立的 GdkWindow，
// 而设置窗口没有 RGBA visual —— 子窗口的 rgba 背景会与它自己的不透明
// 底色混合，结果永远是一块实色，透不出父容器的条纹。
const cssPreviewMat = `
#opacity-preview {
	background-color: transparent;
	background-image: none;
	border: none;
	/* 圆角由 draw 回调里的 cairo 自己画（要和真实面板的 12px 圆角一模一样，
	   CSS 只负责清空底色；否则预览是圆角、面板是直角，参考价值就没了）。 */
	border-radius: 0;
}
`

// SetupGlassWindow 让窗口真正支持“背景半透明、内容实心”。
//
// 关键前提是 **RGBA visual**：只有 GdkWindow 带 alpha 通道，CSS 里的
// rgba() 背景才会输出成半透明像素交给合成器；否则 GTK 会把 alpha 与
// 窗口底色（黑）混合，面板反而变暗。必须在 Realize 之前调用
// （gtk_widget_set_visual 对已 realize 的窗口无效）。
//
// 返回 false 表示当前环境不支持（五合成器 / 无 ARGB visual），
// 调用方应退回“整窗 opacity”方案。
func SetupGlassWindow(win *gtk.Window) bool {
	if win == nil {
		return false
	}
	scr, err := gdk.ScreenGetDefault()
	if err != nil || scr == nil {
		return false
	}
	if !scr.IsComposited() {
		return false // 没有合成器：没人替 alpha 通道做混合
	}
	vis, err := scr.GetRGBAVisual()
	if err != nil || vis == nil {
		return false
	}
	win.SetVisual(vis)
	return true
}

// WidgetBG 读取 widget 计算后的背景色（调试“样式到底有没有命中”用）。
func WidgetBG(w *gtk.Widget) (r, g, b float64) {
	if w == nil {
		return 0, 0, 0
	}
	var cr, cg, cb C.double
	C.panelBG(C.ulong(w.Native()), &cr, &cg, &cb)
	return float64(cr), float64(cg), float64(cb)
}

func cssFor(theme string, alpha float64, font Font) string {
	base := cssLight
	sbar := "0, 0, 0" // 浅色皮肤用深色滑块
	if theme == "dark" {
		base = cssDark
		sbar = "255, 255, 255"
	}
	// 先把字体规则并进来再做占位符替换：cssFontRules 里同样有
	// __FONT_FAMILY__，顺序反了会把它原样留在 CSS 里（非法值 → 整条规则被丢）。
	css := base + cssFontRules + cssScrollbar
	css = strings.Replace(css, "__SBAR_RGB__", sbar, -1)
	css = strings.Replace(css, "__PANEL_ALPHA__", fmt.Sprintf("%.3f", alpha), -1)
	css = strings.Replace(css, "__PANEL_RADIUS__", strconv.Itoa(panelRadius), -1)
	css = strings.Replace(css, "__ROW_RADIUS__", strconv.Itoa(rowRadius), -1)
	css = strings.Replace(css, "__PANEL_INSET__", strconv.Itoa(panelInset), -1)
	css = strings.Replace(css, "__FONT_FAMILY__", cssFontFamily(font.Family), -1)
	css = strings.Replace(css, "__PREVIEW_PX__", strconv.Itoa(font.previewSize()), -1)
	css = strings.Replace(css, "__META_PX__", strconv.Itoa(font.metaSize()), -1)
	return css
}

// cssFontRules 把字体族显式落到两处 label 的 class 上。
//
// 只在窗口规则里写 font-family 是不够的：桌面的 GTK 主题普遍会给
// label（或 *）直接写 font-family，而“直接命中的规则”永远赢过继承值，
// 结果就是字号改了、字体族没变（实测 Mint 下 Noto Serif 仍渲染成黑体）。
// id + class 的选择器优先级高于主题的标签选择器，才能稳定覆盖。
//
// 这段在 ApplyPreviewTheme 里会随 #clipstack-panel → #opacity-preview
// 一起替换，预览条同样生效。
const cssFontRules = `
#clipstack-panel .crow-preview {
	font: __PREVIEW_PX__px __FONT_FAMILY__;
}
#clipstack-panel .crow-meta {
	font: __META_PX__px __FONT_FAMILY__;
}
`

// cssFontFamily 把字体名拼成 CSS font-family 值。
//
// 只给**一个**字体名，不带逗号分隔的备选列表：GTK3 的 CSS 解析器对
// font-family 只接受单个族名，写成 "A", "B", sans-serif 这种 CSS 标准
// 列表形式会被判为语法错误、整条声明被丢弃——症状是字号改了、字体族
// 完全没变（实测 Mint 上选 Noto Serif 仍渲染成黑体，排查耗时较久）。
// 缺字回退不需要我们操心：Pango 会按 fontconfig 逐字回退，西文用所选
// 字体、汉字自动落到系统里有的中文字体。
//
// 引号保留：字体名普遍带空格，不引会被当成多个 token。
// 名字里的双引号一律剔除，避免拼出语法错误。
func cssFontFamily(family string) string {
	fam := strings.TrimSpace(family)
	if fam == "" {
		fam = SystemFontFamily()
	}
	fam = strings.ReplaceAll(fam, `"`, "")
	if fam == "" {
		return "sans-serif"
	}
	return `"` + fam + `"`
}

// SystemFontFamily 读取当前 GTK 默认字体族（gtk-font-name，形如
// "Noto Sans CJK SC 10"），去掉末尾的字号后返回族名。
func SystemFontFamily() string {
	st, err := gtk.SettingsGetDefault()
	if err != nil || st == nil {
		return "Sans"
	}
	v, err := st.GetProperty("gtk-font-name")
	if err != nil {
		return "Sans"
	}
	name, _ := v.(string)
	name = strings.TrimSpace(name)
	if name == "" {
		return "Sans"
	}
	// 末尾是字号（可能是 "10" / "10.5"），也可能是 "Bold 10"：只剥数字。
	if i := strings.LastIndex(name, " "); i > 0 {
		if _, err := strconv.ParseFloat(strings.TrimSpace(name[i+1:]), 64); err == nil {
			name = strings.TrimSpace(name[:i])
		}
	}
	if name == "" {
		return "Sans"
	}
	return name
}

// fontCandidates 是“常用字体”候选，按中文 UI 的常见程度排序。
// 只列出系统里真正装了的（见 CommonFontFamilies），所以不同机器上
// 下拉框长度会不同，但每一项都一定能用。
var fontCandidates = []string{
	"Noto Sans CJK SC",
	"Source Han Sans SC",
	"WenQuanYi Micro Hei",
	"WenQuanYi Zen Hei",
	"Droid Sans Fallback",
	"Noto Sans",
	"DejaVu Sans",
	"Ubuntu",
	"Cantarell",
	"Noto Serif CJK SC",
	"Noto Sans Mono CJK SC",
	"DejaVu Sans Mono",
	"Ubuntu Mono",
	"JetBrains Mono",
}

// ListFontFamilies 返回系统已安装的全部字体族（按名称排序）。
func ListFontFamilies() []string {
	arr := C.cs_list_font_families()
	if arr == nil {
		return nil
	}
	defer C.cs_ptr_array_free(arr)
	n := int(C.cs_ptr_array_len(arr))
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		if cs := C.cs_ptr_array_get(arr, C.guint(i)); cs != nil {
			out = append(out, C.GoString(cs))
		}
	}
	sort.Strings(out)
	return out
}

// CommonFontFamilies 返回下拉框要展示的“常用字体”：系统默认字体排第一，
// 其后是已安装的候选字体（去重、保持候选顺序）。
// 候选一个都没装时至少返回系统默认字体，保证下拉框不为空。
func CommonFontFamilies() []string {
	installed := make(map[string]string) // 小写 → 实际名称
	for _, f := range ListFontFamilies() {
		installed[strings.ToLower(f)] = f
	}
	sys := SystemFontFamily()
	seen := make(map[string]bool)
	out := make([]string, 0, len(fontCandidates)+1)
	add := func(name string) {
		key := strings.ToLower(strings.TrimSpace(name))
		if key == "" || seen[key] {
			return
		}
		real, ok := installed[key]
		if !ok {
			return // 没装：不列，避免用户选了却回退到别的字体
		}
		seen[key] = true
		out = append(out, real)
	}
	add(sys)
	for _, f := range fontCandidates {
		add(f)
	}
	if len(out) == 0 {
		out = append(out, sys)
	}
	return out
}

// resolveTheme 把 "auto" 解析为 light / dark：优先看 GTK 主题名中是否含 dark
// （Mint-Y-Dark 等薄荷主题命名惯例），再退而求其次查 prefer-dark-theme 属性。
func resolveTheme(theme string) string {
	switch theme {
	case "light", "dark":
		return theme
	}
	st, err := gtk.SettingsGetDefault()
	if err != nil {
		return "light"
	}
	if v, err := st.GetProperty("gtk-theme-name"); err == nil {
		if name, ok := v.(string); ok && strings.Contains(strings.ToLower(name), "dark") {
			return "dark"
		}
	}
	if v, err := st.GetProperty("gtk-application-prefer-dark-theme"); err == nil {
		if b, ok := v.(bool); ok && b {
			return "dark"
		}
	}
	return "light"
}
