package store

import (
	"os"
	"path/filepath"
	"testing"

	"clipstack/internal/fileclip"
)

// setup 把 HOME 指到临时目录，避免测试污染真实历史。
func setup(t *testing.T, max int) *Store {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	s, err := New(max)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func TestAddFilesKeepsPathReference(t *testing.T) {
	s := setup(t, 10)

	dir := t.TempDir()
	file := filepath.Join(dir, "报告 2026.pdf")
	if err := os.WriteFile(file, []byte("real content"), 0o600); err != nil {
		t.Fatal(err)
	}

	if !s.AddFiles([]string{file}) {
		t.Fatal("AddFiles 应新增一条记录")
	}
	e, ok := s.Get(0)
	if !ok || e.Kind != KindFile {
		t.Fatalf("首条应为文件条目，得到 %+v", e)
	}
	if len(e.Files) != 1 || e.Files[0] != file {
		t.Fatalf("应只记录引用路径，得到 %v", e.Files)
	}
	if e.Text != "" || e.Image != "" {
		t.Fatalf("文件条目不应内嵌内容：text=%q image=%q", e.Text, e.Image)
	}

	// 与最新一条完全相同：不重复插入
	if s.AddFiles([]string{file, file}) {
		t.Fatal("与最新条目相同的复制不应新增")
	}
	if s.Len() != 1 {
		t.Fatalf("同一组路径应去重，当前 %d 条", s.Len())
	}

	// 另一组文件进来后，再复制旧的这组：应置顶而不是重复
	other := filepath.Join(dir, "b.txt")
	if err := os.WriteFile(other, []byte("y"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !s.AddFiles([]string{other}) {
		t.Fatal("新的一组文件应新增")
	}
	if !s.AddFiles([]string{file}) {
		t.Fatal("历史里已有的路径再次复制应置顶")
	}
	if s.Len() != 2 {
		t.Fatalf("置顶不应产生重复条目，当前 %d 条", s.Len())
	}
	if e, _ := s.Get(0); len(e.Files) != 1 || e.Files[0] != file {
		t.Fatalf("最新一条应是刚复制的文件，得到 %v", e.Files)
	}

	// 关键：清理历史绝不删除磁盘上的真实文件
	if n := s.Clear(); n != 2 {
		t.Fatalf("Clear 应清掉 1 条，得到 %d", n)
	}
	for _, p := range []string{file, other} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("Clear 删掉了用户的真实文件 %s: %v", p, err)
		}
	}
}

func TestAddFilesSurvivesReload(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	file := filepath.Join(home, "keep.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	s1, err := New(10)
	if err != nil {
		t.Fatal(err)
	}
	if !s1.AddFiles([]string{file}) {
		t.Fatal("AddFiles 失败")
	}
	if err := s1.Save(); err != nil {
		t.Fatal(err)
	}

	s2, err := New(10)
	if err != nil {
		t.Fatal(err)
	}
	if s2.Len() != 1 {
		t.Fatalf("重启后应保留文件条目，得到 %d 条", s2.Len())
	}
	e, _ := s2.Get(0)
	if e.Kind != KindFile || len(e.Files) != 1 || e.Files[0] != file {
		t.Fatalf("重启后条目内容不对: %+v", e)
	}
}

// 路径失效（文件被删/U 盘拔掉）不应让条目在重启时凭空消失。
func TestFileEntryKeptWhenPathMissing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	file := filepath.Join(home, "gone.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	s1, _ := New(10)
	s1.AddFiles([]string{file})
	if err := s1.Save(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}

	s2, _ := New(10)
	if s2.Len() != 1 {
		t.Fatalf("路径失效的记录应保留，得到 %d 条", s2.Len())
	}
}

// 淘汰超限条目时也不能删被引用的文件。
func TestTrimKeepsFiles(t *testing.T) {
	s := setup(t, 2)
	dir := t.TempDir()
	for i := 0; i < 4; i++ {
		p := filepath.Join(dir, string(rune('a'+i))+".txt")
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		s.AddFiles([]string{p})
	}
	if s.Len() != 2 {
		t.Fatalf("应按上限裁剪到 2 条，得到 %d", s.Len())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 4 {
		t.Fatalf("被淘汰条目的文件被删了：剩 %d 个", len(entries))
	}
}

func TestFileEntryHashStable(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.txt")
	b := filepath.Join(dir, "b.txt")
	want := fingerprint([]byte(fileclip.Key([]string{a, b})))
	s := setup(t, 10)
	// 绝对路径、带重复项，规范后应与哈希一致
	s.AddFiles([]string{a, b, a})
	e, _ := s.Get(0)
	if e.Hash != want {
		t.Errorf("Hash=%s want %s", e.Hash, want)
	}
}
