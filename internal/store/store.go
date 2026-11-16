// Package store 维护剪贴板历史：内存中的条目列表 + 磁盘持久化。
//
// 持久化布局（XDG 风格，全部位于用户主目录下）：
//
//	~/.local/share/clipstack/
//	  history.json          条目元数据（文本内容直接内嵌）
//	  images/<hash>.png     图片条目的 PNG 文件（以内容指纹命名）
//	  lock                  单实例文件锁
//
// 设计要点：
//   - 所有公开方法内部加锁，可从任意 goroutine 调用；
//   - 写盘采用“临时文件 + rename”的原子写，避免崩溃留下半个 JSON；
//   - 淘汰超出上限的尾部条目时，同步删除**本包自己产生的**图片文件；
//   - 文本与图片统一用内容指纹（sha256 前 64bit hex）去重；
//   - 文件条目只存引用路径（Entry.Files），磁盘上的真实文件**永不**被
//     复制/移动/删除：那不是本程序的数据，删历史不该动用户的文件。
package store

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"clipstack/internal/fileclip"
)

// Kind 区分历史条目类型。
type Kind int

const (
	// KindText 文本条目。
	KindText Kind = iota
	// KindImage 图片条目。
	KindImage
	// KindFile 文件条目：只记录引用路径，不保存文件内容。
	KindFile
)

// String 实现 fmt.Stringer。
func (k Kind) String() string {
	switch k {
	case KindImage:
		return "image"
	case KindFile:
		return "file"
	}
	return "text"
}

// Entry 是一条历史记录。文本内容内嵌在 Text 字段；
// 图片只存元数据与文件名（Image，相对 images/ 目录）；
// 文件只存引用路径（Files，本地绝对路径），内容是文件自身，不在本包内。
type Entry struct {
	ID    string   `json:"id"`
	Kind  Kind     `json:"kind"`
	Text  string   `json:"text,omitempty"`
	Image string   `json:"image,omitempty"`
	Files []string `json:"files,omitempty"`
	W     int      `json:"w,omitempty"`
	H     int      `json:"h,omitempty"`
	Hash  string   `json:"hash,omitempty"`
	Bytes int      `json:"bytes,omitempty"`
	Ts    int64    `json:"ts"`
}

// Store 是历史列表的持有者。
type Store struct {
	mu      sync.Mutex
	entries []Entry // 头部（下标 0）为最新
	dir     string
	imgDir  string
	max     int
}

// maxTextRunes 文本预览/存储的字符级安全上限由 config 控制，这里只兜底。
const fingerprintLen = 8 // hex 字符数（= 32bit 指纹，用于去重足够）

// New 打开（或创建）数据目录并加载历史。
// max 为条目上限（<=0 时按 200 处理）。
func New(max int) (*Store, error) {
	if max <= 0 {
		max = 200
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("无法确定用户主目录: %w", err)
	}
	dir := filepath.Join(home, ".local", "share", "clipstack")
	imgDir := filepath.Join(dir, "images")
	if err := os.MkdirAll(imgDir, 0o700); err != nil {
		return nil, fmt.Errorf("创建数据目录失败: %w", err)
	}
	s := &Store{dir: dir, imgDir: imgDir, max: max}
	s.load()
	return s, nil
}

// Dir 返回数据目录。
func (s *Store) Dir() string { return s.dir }

// ImagePath 返回图片条目的绝对路径。
func (s *Store) ImagePath(e Entry) string {
	if e.Image == "" {
		return ""
	}
	return filepath.Join(s.imgDir, e.Image)
}

// TempImagePath 返回 images 目录内的临时文件路径。
// 必须与最终文件处于同一文件系统，否则 os.Rename 会因跨设备失败
// （/tmp 常为 tmpfs，不能用来中转）。
func (s *Store) TempImagePath() string {
	return filepath.Join(s.imgDir, fmt.Sprintf(".tmp-%d.png", time.Now().UnixNano()))
}

// Len 返回当前条目数。
func (s *Store) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

// Clear 清空全部历史，返回清掉的条目数。
// 供托盘菜单“清空历史记录”调用。
//
// 只删本包自己的数据：文本条目只占 history.json，图片条目删 images/ 下的
// 副本；文件条目**只删记录里的路径字符串**，磁盘上的真实文件不碰——那是
// 用户的东西，不是剪贴板历史的附属物。
func (s *Store) Clear() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.entries)
	for _, e := range s.entries {
		if e.Kind == KindImage && e.Image != "" {
			_ = os.Remove(filepath.Join(s.imgDir, e.Image))
		}
	}
	// 用空切片而不是 nil：JSON 里写 []，避免 history.json 出现 "null"
	// （人和脚本读这个文件时都更容易处理）。
	s.entries = []Entry{}
	_ = s.saveLocked()
	return n
}

// SetMax 更新条目上限并立即按新上限裁剪（设置界面保存时调用）。
func (s *Store) SetMax(n int) {
	if n <= 0 {
		n = 200
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.max = n
	s.trimLocked()
	_ = s.saveLocked()
}

// Get 按下标取条目（0 为最新）。
func (s *Store) Get(i int) (Entry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i < 0 || i >= len(s.entries) {
		return Entry{}, false
	}
	return s.entries[i], true
}

// AddText 记录一条文本。返回是否真的新增（重复返回 false）。
// maxBytes 为单条文本字节上限，超过则截断（保住前半部分）。
func (s *Store) AddText(text string, maxBytes int) bool {
	if maxBytes <= 0 {
		maxBytes = 512 * 1024
	}
	text = strings.TrimLeft(text, " \t\r\n") // 仅去首部不可见空白，保留内部排版
	if text == "" {
		return false
	}
	if len(text) > maxBytes {
		b := []byte(text)
		// 在 UTF-8 边界处截断，避免存下半个字符
		cut := maxBytes
		for cut > 0 && b[cut]&0xC0 == 0x80 {
			cut--
		}
		text = string(b[:cut]) + "…"
	}
	hash := fingerprint([]byte(text))

	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addLocked(Entry{
		ID:    newID(),
		Kind:  KindText,
		Text:  text,
		Bytes: len(text),
		Hash:  hash,
		Ts:    time.Now().Unix(),
	})
}

// AddImageFile 把一个已写好的 PNG 临时文件收编为图片条目。
// 返回是否新增。失败（移动文件出错）时返回 false。
func (s *Store) AddImageFile(tmpPath string, w, h int, hash string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if hash == "" {
		data, err := os.ReadFile(tmpPath)
		if err != nil {
			return false
		}
		hash = fingerprint(data)
	}
	e := Entry{
		ID:    newID(),
		Kind:  KindImage,
		Image: hash + ".png",
		W:     w,
		H:     h,
		Hash:  hash,
		Ts:    time.Now().Unix(),
	}
	added := s.addLocked(e)
	if !added {
		// 与最新一条重复：丢弃临时文件
		_ = os.Remove(tmpPath)
		return false
	}
	dst := filepath.Join(s.imgDir, e.Image)
	if err := os.Rename(tmpPath, dst); err != nil {
		// 目标已存在（历史上存过同内容图片）时，rename 覆盖失败则尝试先删
		_ = os.Remove(dst)
		if err2 := os.Rename(tmpPath, dst); err2 != nil {
			// 文件移不进去：回滚条目，保持内存与磁盘一致
			s.removeIndexLocked(0)
			return false
		}
	}
	return true
}

// AddFiles 记录一组被复制的文件（只存引用路径）。
// 返回是否真的新增（与最新一条完全相同返回 false）。
//
// 不读取、不复制、不移动、不删除磁盘上的文件：本程序只做「路径备忘录」，
// 真实文件始终归原位置所有。路径不存在时也照记（可能是暂时未挂载的卷），
// 粘贴前由调用方用 fileclip.Existing 再筛一次。
func (s *Store) AddFiles(paths []string) bool {
	paths = fileclip.Normalize(paths)
	if len(paths) == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addLocked(Entry{
		ID:    newID(),
		Kind:  KindFile,
		Files: paths,
		Hash:  fingerprint([]byte(fileclip.Key(paths))),
		Bytes: len(paths),
		Ts:    time.Now().Unix(),
	})
}

// addLocked 去重 + 头插 + 淘汰。调用方需已持有锁。
func (s *Store) addLocked(e Entry) bool {
	if len(s.entries) > 0 && s.entries[0].Hash == e.Hash {
		return false // 与最新条目内容相同，忽略
	}
	// 若历史上已有相同内容，先移除旧条目，使其重新置顶
	s.removeHashLocked(e.Hash)
	s.entries = append([]Entry{e}, s.entries...)
	s.trimLocked()
	return true
}

// removeHashLocked 删除所有与 hash 相同的条目（含其图片文件）。
func (s *Store) removeHashLocked(hash string) {
	for i := len(s.entries) - 1; i >= 0; i-- {
		if s.entries[i].Hash == hash {
			s.removeIndexLocked(i)
		}
	}
}

// removeIndexLocked 删除下标 i 的条目；图片条目同时删除其副本文件。
// 文件条目只删记录（Entry.Files 是引用，不是本程序的副本）。
func (s *Store) removeIndexLocked(i int) {
	if i < 0 || i >= len(s.entries) {
		return
	}
	e := s.entries[i]
	if e.Kind == KindImage && e.Image != "" {
		_ = os.Remove(filepath.Join(s.imgDir, e.Image))
	}
	s.entries = append(s.entries[:i], s.entries[i+1:]...)
}

// trimLocked 淘汰超限的尾部条目。
func (s *Store) trimLocked() {
	for len(s.entries) > s.max {
		s.removeIndexLocked(len(s.entries) - 1)
	}
}

// load 读取 history.json；图片文件丢失的条目被丢弃。
func (s *Store) load() {
	data, err := os.ReadFile(filepath.Join(s.dir, "history.json"))
	if err != nil {
		return
	}
	var entries []Entry
	if err := json.Unmarshal(data, &entries); err != nil {
		return
	}
	valid := make([]Entry, 0, len(entries))
	for _, e := range entries {
		switch e.Kind {
		case KindImage:
			if e.Image == "" {
				continue
			}
			if _, err := os.Stat(filepath.Join(s.imgDir, e.Image)); err != nil {
				continue
			}
		case KindFile:
			// 文件条目只保留路径：路径暂时不可用（U 盘未挂载、文件被临时
			// 移走）也照样保留，不因为一次 Stat 失败就把用户的历史烧掉。
			e.Files = fileclip.Normalize(e.Files)
			if len(e.Files) == 0 {
				continue
			}
			if e.Hash == "" {
				e.Hash = fingerprint([]byte(fileclip.Key(e.Files)))
			}
			if e.Bytes == 0 {
				e.Bytes = len(e.Files)
			}
		default:
			if e.Text == "" {
				continue
			}
		}
		if e.ID == "" {
			e.ID = newID()
		}
		valid = append(valid, e)
	}
	if len(valid) > s.max {
		// 上限调小后启动：从尾部淘汰
		for _, e := range valid[s.max:] {
			if e.Kind == KindImage && e.Image != "" {
				_ = os.Remove(filepath.Join(s.imgDir, e.Image))
			}
		}
		valid = valid[:s.max]
	}
	s.entries = valid
}

// Save 原子化把当前历史写盘。程序退出与防抖定时器都会调用。
func (s *Store) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked()
}

// saveLocked 已持锁的落盘实现（供 Clear 等持锁路径复用）。
func (s *Store) saveLocked() error {
	data, err := json.MarshalIndent(s.entries, "", " ")
	if err != nil {
		return err
	}
	p := filepath.Join(s.dir, "history.json")
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func fingerprint(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:fingerprintLen/2])
}

func newID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return fmt.Sprintf("%x", b)
}
