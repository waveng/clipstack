// Package tray 实现系统面板栏托盘图标。
//
// 采用 StatusNotifierItem（SNI，org.kde.StatusNotifierItem）协议 +
// DBusMenu（com.canonical.dbusmenu）菜单协议——这是 Cinnamon/GNOME/KDE
// 等现代桌面的标准托盘方案（微信、搜狗拼音图标即此协议）：
//
//   - 图标显示在面板托盘区，与网络/音量等系统图标并排（按注册顺序，
//     新注册的排在该区右端）；
//   - ItemIsMenu=false：桌面左键点击发出 Activate → 打开历史面板；
//   - 右键弹出 DBusMenu：设置… / 重启 / 清除 / 退出 clipstack；菜单由桌面
//     （Cinnamon: xapp-sn-watcher + libdbusmenu-gtk）按本对象导出的布局
//     渲染，点击经 EventGroup("clicked") 回到本进程（注意：libdbusmenu-gtk
//     只发 EventGroup，不发单个 Event，两者都必须实现）；
//   - Title/ToolTip 承载运行状态（条数、快捷键），变化即推送。
//
// 与旧 GtkStatusIcon（XEmbed，Cinnamon 默认不显示）相比，SNI 无需
// 任何用户设置即出现在面板上。
package tray

import (
	"embed"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/prop"
	"github.com/gotk3/gotk3/gdk"
)

//go:embed icons/*.png
var embeddedFS embed.FS

// Event 托盘交互事件，由应用层消费（经 glib.IdleAdd 回主线程执行）。
type Event int

const (
	// EvToggle 左键点击或菜单“打开历史面板”：切换历史面板显示。
	EvToggle Event = iota
	// EvClear 菜单“清空历史记录”。
	EvClear
	// EvQuit 菜单“退出”。
	EvQuit
	// EvSettings 菜单“设置…”。
	EvSettings
	// EvMenu 右键点击：由应用层在鼠标位置弹出自己的 GTK 菜单
	// （仅作为兜底：当宿主没有读取 DBusMenu 而是直接调用 ContextMenu 时使用）。
	EvMenu
	// EvRestart 菜单“重启”。
	EvRestart
)

// Events 托盘事件通道（带缓冲，溢出时丢弃，避免阻塞 D-Bus 分发）。
var Events = make(chan Event, 16)

func emit(e Event) {
	select {
	case Events <- e:
	default:
	}
}

// debugf 在设置 CLIPSTACK_DEBUG 环境变量时输出调试日志。
func debugf(format string, args ...interface{}) {
	if os.Getenv("CLIPSTACK_DEBUG") == "" {
		return
	}
	fmt.Fprintf(os.Stderr, "clipstack[tray]: "+format+"\n", args...)
}

// SNI 接口与对象路径常量。
const (
	ifaceItem   = "org.kde.StatusNotifierItem"
	ifaceMenu   = "com.canonical.dbusmenu"
	itemPath    = "/StatusNotifierItem"
	menuPath    = "/Menu"
	watcherName = "org.kde.StatusNotifierWatcher"
	watcherPath = "/StatusNotifierWatcher"
)

// ToolTip 是 SNI 的 ToolTip 属性结构 (sa(iiay)ss)。
type toolTip struct {
	IconName string
	Pixmaps  []iconPixmap
	Title    string
	Desc     string
}

// iconPixmap 是 SNI 的图标位图结构 (iiay)：ARGB32 原始数据。
type iconPixmap struct {
	W, H int32
	Data []byte
}

// Tray 托盘图标句柄。
type Tray struct {
	conn  *dbus.Conn
	props *prop.Properties

	mu      sync.Mutex // 保护状态字段与菜单版本号
	rev     uint32
	ver     string
	hotkey  string
	count   int
	tipDesc string
	menuObj *menuObject
	menuAt  [2]int // 最近一次右键点击的屏幕坐标（GTK 菜单定位用）
}

// menuObject 实现 com.canonical.dbusmenu。
type menuObject struct {
	tray *Tray
	// 菜单树：id → 定义
	items map[int32]menuItem
	order []int32
}

type menuItem struct {
	label   string
	isSep   bool
	event   Event
	enabled bool
}

// WatchWatcher 监视 org.kde.StatusNotifierWatcher 的上线事件，返回：
//   - up：watcher 上线或掉线后重新上线时收到一次通知；
//   - stop：程序退出时释放信号订阅与专用 D-Bus 连接。
//
// 为什么需要它：桌面自启的 clipstack 常常早于 Cinnamon 的 xapp-status
// applet（实测 09:22:02.5 启动、applet 09:22:02.83 才加载），此时 watcher
// 还没在会话总线上注册，RegisterStatusNotifierItem 会返回
// "The name org.kde.StatusNotifierWatcher was not provided by any .service
// files"。只尝试一次的话，整个登录会话都不会有托盘图标；watcher 崩溃重启
// 后已注册的 SNI 项同样会丢失。这里用 DBus 的 NameOwnerChanged 信号驱动
// 重注册，空闲不做任何轮询。
func WatchWatcher() (<-chan struct{}, func(), error) {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return nil, nil, fmt.Errorf("连接会话总线失败: %w", err)
	}
	rule := "type='signal',sender='org.freedesktop.DBus'," +
		"interface='org.freedesktop.DBus',member='NameOwnerChanged'," +
		"arg0='" + watcherName + "'"
	if err := conn.BusObject().Call("org.freedesktop.DBus.AddMatch", 0, rule).Err; err != nil {
		conn.Close()
		return nil, nil, fmt.Errorf("订阅 watcher 信号失败: %w", err)
	}
	sigCh := make(chan *dbus.Signal, 16)
	conn.Signal(sigCh)
	up := make(chan struct{}, 1)
	done := make(chan struct{})
	var stopOnce sync.Once
	notify := func() {
		select {
		case up <- struct{}{}:
		default:
		}
	}
	go func() {
		for {
			select {
			case sig := <-sigCh:
				if sig == nil || sig.Name != "org.freedesktop.DBus.NameOwnerChanged" || len(sig.Body) < 3 {
					continue
				}
				name, _ := sig.Body[0].(string)
				newOwner, _ := sig.Body[2].(string)
				if name == watcherName && newOwner != "" {
					notify()
				}
			case <-done:
				return
			}
		}
	}()
	stop := func() {
		stopOnce.Do(func() {
			close(done)
			conn.RemoveSignal(sigCh)
			_ = conn.BusObject().Call("org.freedesktop.DBus.RemoveMatch", 0, rule)
			conn.Close()
		})
	}
	return up, stop, nil
}

// Close 释放托盘占用的 D-Bus 连接，宿主会在连接断开时移除图标。
// watcher 重新上线后由应用层调用 New 重建，避免留下失效的注册项。
func (t *Tray) Close() {
	if t != nil && t.conn != nil {
		t.conn.Close()
		t.conn = nil
	}
}

// New 建立 D-Bus 会话连接，导出 SNI 对象与菜单，向 watcher 注册。
// version 用于 Title/ToolTip。像素图在此从内嵌 PNG 解码一次。
func New(version string) (*Tray, error) {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return nil, fmt.Errorf("连接会话总线失败: %w", err)
	}

	t := &Tray{conn: conn, ver: version}

	// ---- 菜单 ----
	//
	// 菜单项固定为「设置 / 重启 / 清除 / 退出」（分隔线不算功能项）。
	// 注意：菜单的实际渲染者是桌面（Cinnamon 的 systray applet 经
	// xapp-sn-watcher 用 libdbusmenu-gtk 依据本对象导出的 DBusMenu 构建
	// GtkMenu），因此这里的树结构必须严格符合 dbusmenu 线格式。
	t.menuObj = &menuObject{tray: t, items: map[int32]menuItem{
		1: {label: "设置…", event: EvSettings, enabled: true},
		2: {label: "重启", event: EvRestart, enabled: true},
		3: {label: "清除", event: EvClear, enabled: true},
		4: {isSep: true},
		5: {label: "退出 clipstack", event: EvQuit, enabled: true},
	}, order: []int32{1, 2, 3, 4, 5}}
	if err := conn.Export(t.menuObj, menuPath, ifaceMenu); err != nil {
		conn.Close()
		return nil, fmt.Errorf("导出托盘菜单失败: %w", err)
	}
	// /Menu 的内省接口（godbus 不会自动提供，见 menuIntrospectable 注释）。
	if err := conn.Export(menuIntrospectable{}, menuPath, "org.freedesktop.DBus.Introspectable"); err != nil {
		conn.Close()
		return nil, fmt.Errorf("导出菜单内省接口失败: %w", err)
	}

	// 菜单协议自身的属性（版本号等，供面板端 GetAll 查询）
	menuProps := prop.New(conn, menuPath, prop.Map{
		ifaceMenu: {
			"Version": {Value: uint32(3)},
			"Status":  {Value: "normal"},
			// IconThemePath 在 dbusmenu 中是 as（字符串数组），不是 s；
			// 类型不符会让 libdbusmenu 打印 "does not match expected type" 警告。
			"IconThemePath": {Value: []string{}},
		},
	})
	_ = menuProps

	// ---- SNI 对象属性 ----
	pixmaps, err := loadPixmaps()
	if err != nil {
		conn.Close()
		return nil, err
	}
	themePath := resolveThemePath()

	tool := toolTip{
		IconName: "clipstack",
		Pixmaps:  pixmaps,
		Title:    "clipstack",
		Desc:     fmt.Sprintf("clipstack %s · 运行中", version),
	}
	t.props = prop.New(conn, itemPath, prop.Map{
		ifaceItem: {
			"Category":            {Value: "ApplicationStatus"},
			"Id":                  {Value: "clipstack"},
			"Title":               {Value: "clipstack", Writable: true, Emit: prop.EmitTrue},
			"Status":              {Value: "Active", Writable: true, Emit: prop.EmitTrue},
			"WindowId":            {Value: int32(0)},
			"IconName":            {Value: "clipstack", Writable: true, Emit: prop.EmitTrue},
			"IconThemePath":       {Value: themePath, Writable: true, Emit: prop.EmitTrue},
			"IconPixmap":          {Value: pixmaps, Writable: true, Emit: prop.EmitTrue},
			"OverlayIconName":     {Value: ""},
			"OverlayIconPixmap":   {Value: []iconPixmap{}},
			"AttentionIconName":   {Value: ""},
			"AttentionIconPixmap": {Value: []iconPixmap{}},
			"AttentionMovieName":  {Value: ""},
			"ToolTip":             {Value: tool, Writable: true, Emit: prop.EmitTrue},
			"Menu":                {Value: menuPath},
			"ItemIsMenu":          {Value: false}, // 左键 → Activate
		},
	})
	if err := conn.Export(t, itemPath, ifaceItem); err != nil {
		conn.Close()
		return nil, fmt.Errorf("导出托盘对象失败: %w", err)
	}

	// ---- 向 watcher 注册（用连接唯一名，不占固定总线名）----
	//
	// 关键时序：不能先 RequestName 再 Register——xapp-sn-watcher 收到
	// “名字上线”事件后会预先占用注册键，随后的 Register 方法被去重跳过，
	// SnItem 永远不会创建（图标不显示）。微信等第三方 SNI 条目都直接
	// 用连接唯一名（:1.x）注册，规避此问题。
	unique := ""
	for _, n := range conn.Names() {
		if strings.HasPrefix(n, ":") {
			unique = n
			break
		}
	}
	if unique == "" {
		conn.Close()
		return nil, fmt.Errorf("无法获取 D-Bus 连接唯一名")
	}
	watcher := conn.Object(watcherName, watcherPath)
	if err := watcher.Call(ifaceWatcher+".RegisterStatusNotifierItem", 0, unique).Err; err != nil {
		conn.Close()
		return nil, fmt.Errorf("注册托盘失败: %w", err)
	}
	return t, nil
}

// ifaceWatcher 注册方法所在接口名（watcher 的注册方法在根接口上）。
const ifaceWatcher = "org.kde.StatusNotifierWatcher"

// Activate 左键点击（SNI 协议方法）→ 打开/隐藏历史面板。
func (t *Tray) Activate(x, y int32) *dbus.Error {
	debugf("Activate(%d,%d)", x, y)
	emit(EvToggle)
	return nil
}

// SecondaryActivate 中键点击 → 同样打开面板。
func (t *Tray) SecondaryActivate(x, y int32) *dbus.Error {
	debugf("SecondaryActivate(%d,%d)", x, y)
	emit(EvToggle)
	return nil
}

// ContextMenu 右键 → 由应用层弹出 GTK 菜单（不依赖宿主渲染 DBusMenu）。
func (t *Tray) ContextMenu(x, y int32) *dbus.Error {
	debugf("ContextMenu(%d,%d)", x, y)
	t.mu.Lock()
	t.menuAt = [2]int{int(x), int(y)}
	t.mu.Unlock()
	emit(EvMenu)
	return nil
}

// Scroll 托盘滚轮：忽略。
func (t *Tray) Scroll(deltaX, deltaY int32, orientation string) *dbus.Error {
	return nil
}

// MenuPos 返回最近一次右键点击的屏幕坐标（用于定位自绘菜单）。
func (t *Tray) MenuPos() (int, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.menuAt[0], t.menuAt[1]
}

// SetTooltip 更新运行状态（Title 与悬浮提示）。
func (t *Tray) SetTooltip(s string) {
	t.mu.Lock()
	t.tipDesc = s
	t.mu.Unlock()
	t.pushStatus()
}

// SetCount 更新历史条数并同步标题。
func (t *Tray) SetCount(n int) {
	t.mu.Lock()
	t.count = n
	t.mu.Unlock()
	t.pushStatus()
}

// SetHotkey 更新提示中的快捷键。
func (t *Tray) SetHotkey(h string) {
	t.mu.Lock()
	t.hotkey = h
	t.mu.Unlock()
	t.pushStatus()
}

// SetVisible 显隐托盘图标（Status 属性）。
func (t *Tray) SetVisible(v bool) {
	status := "Active"
	if !v {
		status = "Passive"
	}
	t.props.Set(ifaceItem, "Status", dbus.MakeVariant(status))
}

// pushStatus 把 Title/ToolTip 当前值推送到 D-Bus（触发 PropertiesChanged）。
//
// 悬浮框里“条数”必须放在第一行、且只有一处来源：t.count 由应用层用
// store.Len() 喂进来。早期标题写作 "clipstack <版本> · N 条历史"，
// 版本号夹在中间，既容易被误读成条数的一部分，也在视觉上抢了重点；
// 现在标题只留条数，版本/快捷键放到描述行。
func (t *Tray) pushStatus() {
	t.mu.Lock()
	title := fmt.Sprintf("clipstack · %d 条历史", t.count)
	parts := make([]string, 0, 3)
	if t.tipDesc != "" {
		parts = append(parts, t.tipDesc)
	}
	if t.ver != "" {
		parts = append(parts, "v"+t.ver)
	}
	if t.hotkey != "" {
		parts = append(parts, "快捷键 "+t.hotkey)
	}
	parts = append(parts, "左键打开面板，右键菜单")
	desc := strings.Join(parts, " · ")
	t.mu.Unlock()
	t.props.SetMust(ifaceItem, "Title", title)
	t.props.SetMust(ifaceItem, "ToolTip", toolTip{
		IconName: "clipstack",
		Title:    title,
		Desc:     desc,
	})
}

// ---------- DBusMenu 实现 ----------
//
// 线格式极其关键：GetLayout 的返回必须是 (u (ia{sv}av))——第二个返回值是
// **结构体本身**，不是 variant。曾把布局包成 dbus.MakeVariant(...) 返回，
// 线上签名变成 (u v)，libdbusmenu-gtk 依据静态代理声明校验失败后直接丢弃
// 整个布局：桌面照样弹出一个菜单窗口，但里面一项都没有（表现为“空白菜单”）。
// 因此下面的类型定义与字段顺序必须与规范逐字对应，且 Children 用非 nil
// 的空切片保证编码为 av。

// GetLayout 返回菜单树（dbusmenu 协议）。
func (m *menuObject) GetLayout(parentID int32, recursionDepth int32, propertyNames []string) (uint32, menuLayoutNode, *dbus.Error) {
	m.tray.mu.Lock()
	rev := m.tray.rev
	m.tray.mu.Unlock()

	if parentID != 0 {
		return rev, m.itemLayout(parentID), nil
	}

	root := menuLayoutNode{
		ID: 0,
		Props: map[string]dbus.Variant{
			// 根节点声明“子项以子菜单形式展开”，Cinnamon/KDE 均读取该属性。
			"children-display": dbus.MakeVariant("submenu"),
		},
		Children: make([]dbus.Variant, 0, len(m.order)),
	}
	for _, id := range m.order {
		root.Children = append(root.Children, dbus.MakeVariant(m.itemLayout(id)))
	}
	return rev, root, nil
}

// itemLayout 构造单个菜单项的 (ia{sv}av) 布局节点。
func (m *menuObject) itemLayout(id int32) menuLayoutNode {
	it := m.items[id]
	props := map[string]dbus.Variant{
		"enabled": dbus.MakeVariant(true),
		"visible": dbus.MakeVariant(true),
	}
	if it.isSep {
		props["type"] = dbus.MakeVariant("separator")
	} else {
		props["type"] = dbus.MakeVariant("standard")
		props["label"] = dbus.MakeVariant(it.label)
		props["enabled"] = dbus.MakeVariant(it.enabled)
	}
	return menuLayoutNode{ID: id, Props: props, Children: []dbus.Variant{}}
}

// menuLayoutNode 对应 dbusmenu 的 (ia{sv}av)。
// 字段顺序即线格式顺序：i → a{sv} → av，不可调整。
type menuLayoutNode struct {
	ID       int32
	Props    map[string]dbus.Variant
	Children []dbus.Variant
}

// GetGroupProperties 批量取属性（部分桌面实现会调用）。
//
// 规范签名是 (ai as) → a(ia{sv})，**没有** revision 返回值。早期实现多返回
// 了一个 uint32，线上签名变成 (a(ia{sv})u)，libdbusmenu 报
// “返回类型…但预期的是…” 后放弃整份属性，菜单因此为空。
func (m *menuObject) GetGroupProperties(ids []int32, propertyNames []string) ([]menuProps, *dbus.Error) {
	out := []menuProps{}
	for _, id := range ids {
		if it, ok := m.items[id]; ok {
			p := map[string]dbus.Variant{
				"type":    dbus.MakeVariant(map[bool]string{true: "separator", false: "standard"}[it.isSep]),
				"enabled": dbus.MakeVariant(true),
				"visible": dbus.MakeVariant(true),
			}
			if !it.isSep {
				p["enabled"] = dbus.MakeVariant(it.enabled)
				p["label"] = dbus.MakeVariant(it.label)
			}
			out = append(out, menuProps{ID: id, Props: p})
		}
	}
	return out, nil
}

// menuProps 是 GetGroupProperties 的返回元素 (ia{sv})。
type menuProps struct {
	ID    int32
	Props map[string]dbus.Variant
}

// AboutToShow 菜单即将展示：返回 false（布局未变）。
func (m *menuObject) AboutToShow(id int32) (bool, *dbus.Error) { return false, nil }

// AboutToShowGroup 批量版 AboutToShow（dbusmenu 要求实现，返回需更新的 id）。
func (m *menuObject) AboutToShowGroup(ids []int32) ([]int32, []int32, *dbus.Error) {
	return []int32{}, []int32{}, nil
}

// dispatch 把一次菜单事件映射成应用内事件。
func (m *menuObject) dispatch(id int32, eventID string) {
	if eventID != "clicked" {
		return
	}
	if it, ok := m.items[id]; ok && !it.isSep {
		debugf("menu clicked id=%d label=%q", id, it.label)
		emit(it.event)
	}
}

// Event 单项事件分发（dbusmenu 规范中的单个版，部分宿主使用）。
func (m *menuObject) Event(id int32, eventID string, data dbus.Variant, timestamp uint32) *dbus.Error {
	m.dispatch(id, eventID)
	return nil
}

// menuEvent 是 EventGroup 的入参元素，线格式 (isvu)：id / eventId / data / timestamp。
// 字段顺序不可调整。
type menuEvent struct {
	ID        int32
	EventID   string
	Data      dbus.Variant
	Timestamp uint32
}

// EventGroup 批量事件分发 —— 这才是真实点击走的路径。
//
// libdbusmenu-gtk（Cinnamon 的 xapp-sn-watcher 用它构建并弹菜单）在菜单项被
// 激活时调用的是 EventGroup(a(isvu))，**从不**调用单个 Event。只实现 Event
// 时，D-Bus 会以 UnknownMethod 回复，而客户端对此错误不做任何提示，表现为
// “菜单能弹出、能点到、但点了毫无反应”。dbus-monitor 抓到的实际调用为：
//
//	member=EventGroup  array [ struct { int32 1  string "clicked"  variant int32 0  uint32 0 } ]
func (m *menuObject) EventGroup(events []menuEvent) *dbus.Error {
	for _, e := range events {
		m.dispatch(e.ID, e.EventID)
	}
	return nil
}

// ---------- 内省 ----------
//
// godbus 的 Export 不会自动提供 org.freedesktop.DBus.Introspectable，
// 而 KDE/部分调试工具在读取托盘菜单前会先做内省。补上它可避免这类宿主
// 因 “UnknownInterface” 而放弃读取菜单。

// menuIntrospectable 为 /Menu 提供最小可用的内省 XML。
type menuIntrospectable struct{}

// Introspect 返回 com.canonical.dbusmenu 的方法签名。
func (menuIntrospectable) Introspect() (string, *dbus.Error) {
	return `<!DOCTYPE node PUBLIC "-//freedesktop//DTD D-BUS Object Introspection 1.0//EN"
 "http://www.freedesktop.org/standards/dbus/1.0/introspect.dtd">
<node>
  <interface name="com.canonical.dbusmenu">
    <method name="GetLayout">
      <arg name="parentId" type="i" direction="in"/>
      <arg name="recursionDepth" type="i" direction="in"/>
      <arg name="propertyNames" type="as" direction="in"/>
      <arg name="revision" type="u" direction="out"/>
      <arg name="layout" type="(ia{sv}av)" direction="out"/>
    </method>
    <method name="GetGroupProperties">
      <arg name="ids" type="ai" direction="in"/>
      <arg name="propertyNames" type="as" direction="in"/>
      <arg name="properties" type="a(ia{sv})" direction="out"/>
    </method>
    <method name="AboutToShow">
      <arg name="id" type="i" direction="in"/>
      <arg name="needUpdate" type="b" direction="out"/>
    </method>
    <method name="AboutToShowGroup">
      <arg name="ids" type="ai" direction="in"/>
      <arg name="updatesNeeded" type="ai" direction="out"/>
      <arg name="idErrors" type="ai" direction="out"/>
    </method>
    <method name="Event">
      <arg name="id" type="i" direction="in"/>
      <arg name="eventId" type="s" direction="in"/>
      <arg name="data" type="v" direction="in"/>
      <arg name="timestamp" type="u" direction="in"/>
    </method>
    <method name="EventGroup">
      <arg name="events" type="a(isvu)" direction="in"/>
    </method>
  </interface>
</node>`, nil
}

// ---------- 图标与路径 ----------

// loadPixmaps 把内嵌 PNG 解码为 ARGB32 位图（22/48 两档，SNI IconPixmap）。
// 必须在 GTK 主线程调用。内嵌 PNG 先落到临时文件再走 gdk-pixbuf 解码。
func loadPixmaps() ([]iconPixmap, error) {
	var out []iconPixmap
	for _, name := range []string{"icons/panel-22.png", "icons/panel-48.png"} {
		data, err := embeddedFS.ReadFile(name)
		if err != nil {
			return nil, err
		}
		tmp := filepath.Join(os.TempDir(), fmt.Sprintf("clipstack-tray-%s-%d.png",
			filepath.Base(name), os.Getpid()))
		if err := os.WriteFile(tmp, data, 0o600); err != nil {
			return nil, err
		}
		pix, err := gdk.PixbufNewFromFileAtScale(tmp, -1, -1, true)
		_ = os.Remove(tmp)
		if err != nil {
			return nil, err
		}
		// gotk3 给每个 Pixbuf 都装了 unref 的 finalizer，这里显式 Unref 之前
		// 必须先撤销它，否则 GC 之后 finalizer 会再 unref 一次已释放的对象
		// （实测：启动约 2 秒后 SIGSEGV，栈落在 g_object_unref）。
		runtime.SetFinalizer(pix, nil)
		defer pix.Unref()
		out = append(out, pixbufToARGB(pix))
	}
	return out, nil
}

// pixbufToARGB 把 RGBA Pixbuf 转为 SNI 要求的 ARGB32（网络字节序）。
func pixbufToARGB(pix *gdk.Pixbuf) iconPixmap {
	w := int32(pix.GetWidth())
	h := int32(pix.GetHeight())
	ch := pix.GetNChannels()
	rgba := pix.GetPixels()
	stride := pix.GetRowstride()
	hasAlpha := pix.GetHasAlpha()
	buf := make([]byte, int(w*h)*4)
	i := 0
	for y := int32(0); y < h; y++ {
		row := rgba[int(y)*stride : int(y)*stride+int(w)*ch]
		for x := int32(0); x < w; x++ {
			px := row[x*int32(ch) : x*int32(ch)+int32(ch)]
			var a byte = 255
			if hasAlpha && ch == 4 {
				a = px[3]
			}
			// AARRGGBB，大端
			buf[i+0] = a
			buf[i+1] = px[0]
			buf[i+2] = px[1]
			buf[i+3] = px[2]
			i += 4
		}
	}
	return iconPixmap{W: w, H: h, Data: buf}
}

// resolveThemePath 返回可作为 SNI IconThemePath 的图标目录：
// 优先 exe 相对路径（deb/AppImage 布局），其次开发树 assets/icons。
// 该目录下应有 hicolor/<size>/apps/clipstack.png 结构。
func resolveThemePath() string {
	var cands []string
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		cands = append(cands,
			filepath.Join(dir, "..", "share", "icons"),  // deb / AppImage
			filepath.Join(dir, "..", "assets", "icons"), // 开发树
		)
	}
	cands = append(cands, "/usr/share/icons")
	for _, p := range cands {
		if st, err := os.Stat(filepath.Join(p, "hicolor", "22x22", "apps", "clipstack.png")); err == nil && !st.IsDir() {
			abs, _ := filepath.Abs(p)
			return abs
		}
	}
	return ""
}
