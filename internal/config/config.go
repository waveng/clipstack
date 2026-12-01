// Package config 负责 clipstack 的配置加载、默认值与持久化。
// 配置文件位置：~/.config/clipstack/config.json（JSON 格式，UTF-8）。
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Version 程序版本号（--version 输出、托盘提示、打包文件名共用）。
const Version = "0.0.3"

// Config 是程序全部可配置项。字段含义见 Default() 内注释与 README。
type Config struct {
	// MaxEntries 历史记录条数上限（同时约束磁盘上的图片文件数量）。
	MaxEntries int `json:"max_entries"`
	// Theme 面板主题："light" | "dark" | "auto"（跟随 GTK 桌面主题明暗）。
	Theme string `json:"theme"`
	// Hotkey 全局快捷键，格式如 "Super+v"、"Ctrl+Alt+V"。
	Hotkey string `json:"hotkey"`
	// HotkeyCustom 标记 hotkey 是否由用户显式指定。
	// 为 false 时说明这个值只是“默认值”（例如旧版本按桌面环境自动生成的
	// Ctrl+Alt+v），加载时一律替换为当前默认值——默认值调整后不会被老配置钉死。
	// 用户在设置界面保存过一次后即为 true，此后完全尊重用户的选择。
	HotkeyCustom bool `json:"hotkey_custom"`
	// PanelWidth 面板宽度（像素）。
	PanelWidth int `json:"panel_width"`
	// PanelMaxHeight 面板最大高度（像素），超出后列表内部滚动。
	PanelMaxHeight int `json:"panel_max_height"`
	// PanelOpacity 面板不透明度（百分比 40–100，100 = 完全不透明）。
	// 由 GTK 的窗口级不透明度实现（_NET_WM_WINDOW_OPACITY），
	// 需要窗口管理器开启合成（Cinnamon/Muffin 默认开启）。
	PanelOpacity int `json:"panel_opacity"`
	// PanelFontFamily 面板字体族。空串表示“跟随系统默认字体”
	// （打开设置时按 gtk-font-name 解析出实际字体名显示）。
	PanelFontFamily string `json:"panel_font_family"`
	// PanelFontSize 面板正文字号（px，11–20，默认 14）。
	// 次要信息（时间/类型）自动取 size-3，保证层级不糊在一起。
	PanelFontSize int `json:"panel_font_size"`
	// PasteDelayMs 面板隐藏到模拟 Ctrl+V 之间的延迟（毫秒），
	// 用于等待窗口管理器把焦点交还原目标应用。
	PasteDelayMs int `json:"paste_delay_ms"`
	// TextPreviewLen 文本条目预览的最大字符数。
	TextPreviewLen int `json:"text_preview_len"`
	// MaxTextBytes 单条文本的存储上限（字节），超长截断，防止巨型文本拖垮内存。
	MaxTextBytes int `json:"max_text_bytes"`
}

// Default 返回默认配置。
func Default() Config {
	return Config{
		MaxEntries:     200,
		Theme:          "auto",
		Hotkey:         "Super+v", // 默认组合；冲突由用户在设置里自行更换
		PanelWidth:     480,
		PanelMaxHeight: 420,
		PanelOpacity:   100,
		PanelFontSize:  14, // 比历史版本的 12px 大一档：默认就该“看得清”
		PasteDelayMs:   120,
		TextPreviewLen: 160,
		MaxTextBytes:   512 * 1024,
	}
}

// ClampOpacity 把不透明度限制在 40–100 之间（0 视为未配置 → 100）。
func ClampOpacity(pct int) int {
	if pct <= 0 {
		return 100
	}
	if pct < 40 {
		return 40
	}
	if pct > 100 {
		return 100
	}
	return pct
}

// ClampFontSize 把字号限制在 11–20px（0 视为未配置 → 默认 14）。
//
// 下限 11：再小就和旧版的 10px 元信息一个量级，问题原样复发。
// 上限 20：面板宽度固定 480，字号再大时一行放不下几个字，
// 预览文本只剩省略号，反而更难读。
func ClampFontSize(px int) int {
	if px <= 0 {
		return 14
	}
	if px < 11 {
		return 11
	}
	if px > 20 {
		return 20
	}
	return px
}

// Path 返回配置文件绝对路径。
func Path() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("无法确定用户主目录: %w", err)
	}
	return filepath.Join(home, ".config", "clipstack", "config.json"), nil
}

// Load 读取配置；文件不存在时生成默认配置并落盘。
// 字段缺失或非法时使用默认值兜底，保证程序始终可运行。
//
// 快捷键规则：默认 Super+V。只有 hotkey_custom=true（用户在设置界面里
// 明确选过）时才采用配置里的 hotkey，否则一律用默认值。这样既不会按
// 桌面环境“替用户决定”，也不会让历史版本自动写入的 Ctrl+Alt+v 一直生效。
func Load() Config {
	cfg := Default()
	p, err := Path()
	if err != nil {
		return cfg
	}
	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			_ = cfg.Save()
			return cfg
		}
		return cfg
	}

	var loaded Config
	if err := json.Unmarshal(data, &loaded); err != nil {
		return cfg // 配置损坏时使用默认值，不阻塞启动
	}
	// 逐项合并：仅接受合法值
	if loaded.MaxEntries > 0 && loaded.MaxEntries <= 10000 {
		cfg.MaxEntries = loaded.MaxEntries
	}
	switch loaded.Theme {
	case "light", "dark", "auto":
		cfg.Theme = loaded.Theme
	}
	// 只有用户显式指定过才采用；否则保持默认 Super+V。
	if loaded.HotkeyCustom && loaded.Hotkey != "" {
		cfg.Hotkey = loaded.Hotkey
		cfg.HotkeyCustom = true
	}
	if loaded.PanelWidth >= 240 && loaded.PanelWidth <= 4000 {
		cfg.PanelWidth = loaded.PanelWidth
	}
	if loaded.PanelMaxHeight >= 120 && loaded.PanelMaxHeight <= 8000 {
		cfg.PanelMaxHeight = loaded.PanelMaxHeight
	}
	// 下限 40%：再低文字与背景都糊成一片，等于把面板藏起来。
	if loaded.PanelOpacity >= 40 && loaded.PanelOpacity <= 100 {
		cfg.PanelOpacity = loaded.PanelOpacity
	}
	// 字体族：空串是合法的“跟随系统”；非空时只做长度与空白校验，
	// 具体字体是否存在交给 GTK/Pango 回退（用户可能在别处删了字体）。
	if fam := strings.TrimSpace(loaded.PanelFontFamily); len(fam) <= 128 {
		cfg.PanelFontFamily = fam
	}
	if loaded.PanelFontSize != 0 {
		cfg.PanelFontSize = ClampFontSize(loaded.PanelFontSize)
	}
	if loaded.PasteDelayMs >= 0 && loaded.PasteDelayMs <= 2000 {
		cfg.PasteDelayMs = loaded.PasteDelayMs
	}
	if loaded.TextPreviewLen > 0 && loaded.TextPreviewLen <= 2000 {
		cfg.TextPreviewLen = loaded.TextPreviewLen
	}
	if loaded.MaxTextBytes >= 1024 && loaded.MaxTextBytes <= 16*1024*1024 {
		cfg.MaxTextBytes = loaded.MaxTextBytes
	}
	return cfg
}

// Save 将配置原子写回（先写临时文件再 rename）。
func (c Config) Save() error {
	p, err := Path()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}
