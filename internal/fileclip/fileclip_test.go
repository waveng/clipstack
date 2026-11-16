package fileclip

import (
	"os"
	"path/filepath"
	"testing"
)

func TestURIRoundTrip(t *testing.T) {
	paths := []string{
		"/tmp/plain.txt",
		"/tmp/with space.txt",
		"/tmp/中文 文件名.pdf",
		"/tmp/100%done#1.txt",
		"/tmp/quote'and\"double.txt",
	}
	for _, p := range paths {
		uri := ToURI(p)
		got, ok := FromURI(uri)
		if !ok || got != p {
			t.Errorf("ToURI/FromURI(%q) = %q, %v (uri=%s)", p, got, ok, uri)
		}
	}
}

func TestFromURIRejectsNonLocal(t *testing.T) {
	for _, raw := range []string{
		"https://example.com/a.txt",
		"smb://server/share/a.txt",
		"file://otherhost/tmp/a.txt",
		"",
		"not a uri",
	} {
		if p, ok := FromURI(raw); ok {
			t.Errorf("FromURI(%q) 不应接受，得到 %q", raw, p)
		}
	}
	// file://localhost/... 是本机
	if p, ok := FromURI("file://localhost/tmp/a.txt"); !ok || p != "/tmp/a.txt" {
		t.Errorf("localhost URI 应接受，得到 %q %v", p, ok)
	}
}

func TestParseList(t *testing.T) {
	cases := []struct {
		name string
		data string
		want []string
	}{
		{
			name: "uri-list CRLF",
			data: "file:///tmp/a.txt\r\nfile:///tmp/b%20c.txt\r\n",
			want: []string{"/tmp/a.txt", "/tmp/b c.txt"},
		},
		{
			name: "gnome-copied-files",
			data: "copy\nfile:///tmp/a.txt",
			want: []string{"/tmp/a.txt"},
		},
		{
			name: "cut + 注释 + 空行",
			data: "cut\n# comment\n\nfile:///tmp/a.txt\n",
			want: []string{"/tmp/a.txt"},
		},
		{
			name: "混合协议只保留本地文件",
			data: "https://example.com/x.txt\r\nfile:///tmp/a.txt",
			want: []string{"/tmp/a.txt"},
		},
		{
			name: "尾部 NUL",
			data: "file:///tmp/a.txt\x00",
			want: []string{"/tmp/a.txt"},
		},
	}
	for _, c := range cases {
		got := ParseList(c.data)
		if len(got) != len(c.want) {
			t.Errorf("%s: ParseList=%q want %q", c.name, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%s: ParseList[%d]=%q want %q", c.name, i, got[i], c.want[i])
			}
		}
	}
}

func TestNormalize(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.txt")
	b := filepath.Join(dir, "b.txt")

	got := Normalize([]string{a, a, " " + b + " ", dir + "/./a.txt"})
	want := []string{a, b}
	if len(got) != len(want) {
		t.Fatalf("Normalize=%q want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Normalize[%d]=%q want %q", i, got[i], want[i])
		}
	}
}

func TestExisting(t *testing.T) {
	dir := t.TempDir()
	keep := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(keep, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	miss := filepath.Join(dir, "missing.txt")

	got := Existing([]string{keep, miss})
	if len(got) != 1 || got[0] != keep {
		t.Errorf("Existing=%q want [%q]", got, keep)
	}
	// 目录同样算存在
	if got := Existing([]string{dir}); len(got) != 1 {
		t.Errorf("目录应被保留，得到 %q", got)
	}
}
