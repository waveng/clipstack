// keysyms.go —— 本项目用到的标准 X11 keysym 常量（取自 keysymdef.h）。
//
// 统一在此集中定义，避免依赖 gdk 常量名在不同 gtk 版本/头文件下的差异。
// 特别注意方向键的标准取值（写错会导致对应方向键“完全没反应”）：
//
//	XK_Left  = 0xff51    XK_Up    = 0xff52
//	XK_Right = 0xff53    XK_Down  = 0xff54
//
// 曾因把 Down/Right 写成 0xff53/0xff54（互换）导致真实 ↓ 键不响应，
// 而按 → 却会下移——排查方向键失效时务必先核对这两个数。
package ui

const (
	keyEscape   = 0xff1b // Escape
	keyLeft     = 0xff51 // ←
	keyUp       = 0xff52 // ↑
	keyRight    = 0xff53 // →
	keyDown     = 0xff54 // ↓
	keyReturn   = 0xff0d // Enter（主键区）
	keyKPEnter  = 0xff8d // 小键盘 Enter
	keyISOEnter = 0xfe34 // ISO Enter（部分键盘）

	// 修饰键本体（快捷键录制时忽略）
	keyShiftL         = 0xffe1
	keyShiftR         = 0xffe2
	keyCtrlL          = 0xffe3
	keyCtrlR          = 0xffe4
	keyCapsLock       = 0xffe5
	keyMetaL          = 0xffe7
	keyMetaR          = 0xffe8
	keyAltL           = 0xffe9
	keyAltR           = 0xffea
	keySuperL         = 0xffeb
	keySuperR         = 0xffec
	keyHyperL         = 0xffed
	keyHyperR         = 0xffee
	keyNumLock        = 0xff7f
	keyScrollLock     = 0xff14
	keyISOLevel2Latch = 0xfe51
	keyISOLevel3Shift = 0xfe03
	keyISOLevel5Shift = 0xfe11
)

// gdk 修饰键位掩码（GdkModifierType，标准值）。
const (
	maskShift = 1 << 0
	maskLock  = 1 << 1
	maskCtrl  = 1 << 2
	maskAlt   = 1 << 3 // Mod1
	maskSuper = 1 << 6 // Mod4
)
