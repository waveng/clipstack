// Package fileclip 用「文件引用」处理剪贴板里的文件，而不是文件内容。
//
// 文件管理器复制文件时，剪贴板里放的从来不是文件字节，而是一串 URI
// （text/uri-list）。clipstack 只保存这串引用路径：
//
//   - 抓取：只把绝对路径记进历史，不复制、不移动磁盘上的真实文件；
//   - 粘贴：重新把路径以 text/uri-list / x-special/gnome-copied-files 交给
//     目标程序，由目标程序自己去打开/接收文件；
//   - 清理：历史里删掉的只是路径字符串，磁盘上的文件原封不动。
//
// 本文件只做与 GUI 无关的 URI 解析/规范化，方便单元测试；
// 真正读写剪贴板的 cgo 部分在 clipboard.go。
package fileclip

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// 剪贴板里表示「一组文件」的两种目标格式。
//
//   - text/uri-list 是 ICCCM 标准格式，浏览器、LibreOffice、邮件客户端、
//     各种 Electron 应用都认它；
//   - x-special/gnome-copied-files 是 GNOME/GTK 系文件管理器（Nautilus、Nemo、
//     Caja、Thunar）的私有格式，内容首行为 copy/cut，其余为 URI。
//
// 只给前者，Nautilus 只会把粘贴当成「新建文件」而不是「复制到此处」；
// 只给后者，浏览器又不认。两个都要给。
const (
	TargetURIs        = "text/uri-list"
	TargetGnomeCopied = "x-special/gnome-copied-files"
)

// ToURI 把本地绝对路径转成 file: URI。
func ToURI(path string) string {
	u := url.URL{Scheme: "file", Path: path}
	return u.String()
}

// FromURI 把 file: URI 还原成本地绝对路径。
//
// 只接受本机文件：带主机名（smb://、ftp://、file://otherhost/）或非 file
// 协议的 URL 一律拒绝——它们没有可引用的本地路径，记进历史也没法粘贴。
func FromURI(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "file" {
		return "", false
	}
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		return "", false
	}
	if u.Path == "" {
		return "", false
	}
	return filepath.Clean(u.Path), true
}

// ParseList 解析 URI 列表（text/uri-list 与 gnome-copied-files 共用）。
//
// 规则来自 RFC 2483 / GTK 的实现：
//   - 以 \r\n 或 \n 分行；
//   - 空行与 # 开头的注释行忽略；
//   - gnome-copied-files 的首行可能是 copy/cut，跳过。
func ParseList(data string) []string {
	data = strings.TrimRight(data, "\x00")
	lines := strings.Split(data, "\n")
	if len(lines) > 0 {
		head := strings.TrimSpace(strings.TrimRight(lines[0], "\r"))
		if strings.EqualFold(head, "copy") || strings.EqualFold(head, "cut") {
			lines = lines[1:]
		}
	}
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(strings.TrimRight(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if p, ok := FromURI(line); ok {
			out = append(out, p)
		}
	}
	return out
}

// Normalize 规范化路径列表：转绝对路径、去重，保持原有顺序。
//
// 不做存在性检查（见 Existing）：抓取时调用方自己判断文件是否还在，
// 粘贴时再过滤一次，避免「记录时存在、粘贴时已被删」的竞态。
func Normalize(paths []string) []string {
	out := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		p = filepath.Clean(p)
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

// Existing 过滤掉磁盘上已不存在的路径（文件与目录都算存在）。
//
// 粘贴前必须过一遍：历史是持久化的，用户完全可能在两次使用之间删掉文件
// 或拔掉 U 盘。此时宁可什么都不粘，也不能把一个死路径当文件塞给目标程序。
func Existing(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if _, err := os.Lstat(p); err == nil {
			out = append(out, p)
		}
	}
	return out
}

// Key 返回一组路径的稳定标识，用于「同一次复制」的去重与自身写入识别。
func Key(paths []string) string {
	return strings.Join(paths, "\x00")
}
