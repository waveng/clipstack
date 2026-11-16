package ui

import (
	"strings"
	"testing"
	"unicode/utf8"

	"clipstack/internal/config"
	"clipstack/internal/store"
)

// refPreview 是 previewText 优化前的参考实现（整段 Replace + TrimSpace +
// 截断），用来逐字节校验优化后的“只处理前缀”版本没有改变输出。
func refPreview(text string, limit int) string {
	if limit <= 0 {
		limit = 160
	}
	repl := strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", "  ")
	out := strings.TrimSpace(repl.Replace(text))
	if utf8.RuneCountInString(out) > limit {
		out = string([]rune(out)[:limit]) + "…"
	}
	return out
}

func TestPreviewTextMatchesReference(t *testing.T) {
	cases := []string{
		"",
		"   ",
		"\n\n\r\n\t ",
		"hello",
		"  hello  ",
		"line1\nline2",
		"a\r\nb\r\nc",
		"\tindented\ttext\t",
		"a\tb",
		strings.Repeat("x", 400),
		strings.Repeat("中", 400),
		strings.Repeat(" ", 200) + "start" + strings.Repeat(" ", 300),
		"前" + strings.Repeat("\n", 100) + "后",
		strings.Repeat("\t", 100),
		strings.Repeat("ab\t", 50),
		"  中\t\n文  ",
		"表情🙂🙂🙂" + strings.Repeat("字", 200),
		strings.Repeat("x", 160),
		strings.Repeat("x", 161),
		" \t " + strings.Repeat("y", 159) + " \t ",
	}

	for _, limit := range []int{1, 2, 3, 5, 14, 160, 161, 500} {
		for _, in := range cases {
			p := &Panel{cfg: &config.Config{TextPreviewLen: limit}}
			got := p.previewText(store.Entry{Kind: store.KindText, Text: in})
			want := refPreview(in, limit)
			if got != want {
				t.Fatalf("limit=%d input=%q\n got=%q\nwant=%q", limit, truncateForLog(in), got, want)
			}
		}
	}
}

func truncateForLog(s string) string {
	if len(s) > 40 {
		return s[:40] + "..."
	}
	return s
}
