// Package clipboard 把 fileclip 的路径引用真正写进 GTK 剪贴板（cgo 部分）。
//
// gotk3 v0.6.3 只包装了 gtk_clipboard_set_text/set_image，既没有 set_uris，
// 也没有 set_with_data（后者需要 C 回调 + 生命周期可控的 user_data）。
// 这里用 cgo 补上：text/uri-list 给标准客户端，x-special/gnome-copied-files
// 给 GTK 文件管理器，纯文本给只能接收文本的目标作兜底。
package clipboard

/*
#cgo pkg-config: gtk+-3.0
#include <gtk/gtk.h>
#include <stdlib.h>
#include <string.h>

// 一次写入最多携带的目标格式数（目前 5 个：两种文件格式 + 三种文本兜底）。
#define CS_MAX_TARGETS 8

// cs_payload 是 gtk_clipboard_set_with_data 的 user_data：按 info 下标
// 存放每种目标的字节内容。GTK 在失主（clear_func）之前一直持有它。
typedef struct {
	guint n;
	gchar *data[CS_MAX_TARGETS];
	gint   len[CS_MAX_TARGETS];
} cs_payload;

static void cs_get_cb(GtkClipboard *cb, GtkSelectionData *sel, guint info, gpointer user) {
	cs_payload *p = (cs_payload *)user;
	if (p == NULL || info >= p->n) {
		return;
	}
	gtk_selection_data_set(sel, gtk_selection_data_get_target(sel), 8,
	                       (const guchar *)p->data[info], p->len[info]);
}

static void cs_clear_cb(GtkClipboard *cb, gpointer user) {
	cs_payload *p = (cs_payload *)user;
	if (p == NULL) {
		return;
	}
	for (guint i = 0; i < p->n; i++) {
		g_free(p->data[i]);
	}
	g_free(p);
}

// cs_read_target 读取剪贴板某个目标格式的原始字节（调用方负责 cs_free）。
//
// 不用 gotk3 的 SelectionData.GetData()：v0.6.3 里它的 native() 把
// 「Go 包装结构体的地址」直接当成 GtkSelectionData*，拿到的长度/指针全是
// 垃圾，调用即 SIGSEGV（实测在 slicebytetostring 里崩）。
// 长度上限防御：某些应用会给出异常的 selection 长度，直接 g_malloc 会让
// GLib 因分配失败而 abort（表现为进程凭空退出）。URI 列表远小于 1 MiB。
#define CS_MAX_TARGET_BYTES (1024 * 1024)
static guchar *cs_read_target(GtkClipboard *cb, const gchar *target, gint *out_len) {
	*out_len = 0;
	GtkSelectionData *sel = gtk_clipboard_wait_for_contents(cb, gdk_atom_intern(target, FALSE));
	if (sel == NULL) {
		return NULL;
	}
	gint len = gtk_selection_data_get_length(sel);
	const guchar *data = gtk_selection_data_get_data(sel);
	guchar *copy = NULL;
	if (data != NULL && len > 0 && len <= CS_MAX_TARGET_BYTES) {
		copy = g_malloc((gsize)len);
		memcpy(copy, data, (gsize)len);
		*out_len = len;
	}
	gtk_selection_data_free(sel);
	return copy;
}

// cs_free 与 cs_read_target 的 g_malloc 配对，避免混用不同分配器。
static void cs_free(void *p) { if (p) g_free(p); }

// cs_set_files 把 names[i] 目标绑定到 datas[i]/lens[i] 的内容，并接管剪贴板。
// 返回 0 表示 GTK 拒绝（例如已有另一个 set_with_data 未清理）。
static gboolean cs_set_files(GtkClipboard *cb, const gchar **names,
                             const gchar **datas, const gint *lens, guint n) {
	if (cb == NULL || n == 0 || n > CS_MAX_TARGETS) {
		return 0;
	}
	GtkTargetEntry entries[CS_MAX_TARGETS];
	cs_payload *p = g_malloc0(sizeof(cs_payload));
	p->n = n;
	for (guint i = 0; i < n; i++) {
		entries[i].target = (gchar *)names[i];
		entries[i].flags = 0;
		entries[i].info = i;
		// 深拷贝：Go 侧调用返回后就会释放自己那份缓冲区。
		p->data[i] = g_strndup(datas[i], lens[i]);
		p->len[i] = lens[i];
	}
	if (!gtk_clipboard_set_with_data(cb, entries, n, cs_get_cb, cs_clear_cb, p)) {
		cs_clear_cb(cb, p); // 没接管成功就自己释放，避免泄漏
		return 0;
	}
	return 1;
}
*/
import "C"

import (
	"errors"
	"strings"
	"unsafe"

	"github.com/gotk3/gotk3/gtk"

	"clipstack/internal/fileclip"
)

// ErrNoFiles 表示没有可写入的本地文件（全部已被删除）。
var ErrNoFiles = errors.New("没有可用的文件引用")

// Set 把一组本地路径以「文件」的形式写入剪贴板。
//
// 写进去的是引用（URI），不是文件内容：磁盘上的文件不会被读取、复制、
// 移动或删除。目标程序拿到的就是它自己对这些路径的访问权。
func Set(cb *gtk.Clipboard, paths []string) error {
	if cb == nil || cb.Object == nil || cb.Object.GObject == nil {
		return errors.New("剪贴板不可用")
	}
	paths = fileclip.Existing(fileclip.Normalize(paths))
	if len(paths) == 0 {
		return ErrNoFiles
	}

	uris := make([]string, len(paths))
	for i, p := range paths {
		uris[i] = fileclip.ToURI(p)
	}
	plain := strings.Join(paths, "\n")

	// 目标顺序：文件格式在前，纯文本兜底在后。
	//
	// 兜底不是「退化成粘路径」，而是文件管理器的既有约定：完全不支持文件
	// 的控件（普通文本框）本来就只能收文本，此时给纯路径总比什么都不粘好。
	// 能接收文件的目标（浏览器、聊天窗口、邮件客户端、文件管理器、LibreOffice）
	// 会优先请求上面两种文件格式，拿到的是真正的文件。
	targets := []struct{ name, payload string }{
		{fileclip.TargetGnomeCopied, "copy\n" + strings.Join(uris, "\n")},
		{fileclip.TargetURIs, strings.Join(uris, "\r\n") + "\r\n"},
		{"text/plain;charset=utf-8", plain},
		{"UTF8_STRING", plain},
		{"text/plain", plain},
	}

	n := len(targets)
	names := make([]*C.gchar, n)
	datas := make([]*C.gchar, n)
	lens := make([]C.gint, n)
	free := make([]unsafe.Pointer, 0, 2*n)
	defer func() {
		for _, p := range free {
			C.free(p)
		}
	}()
	for i, t := range targets {
		cn := C.CString(t.name)
		cd := C.CBytes([]byte(t.payload))
		free = append(free, unsafe.Pointer(cn), cd)
		names[i] = (*C.gchar)(unsafe.Pointer(cn))
		datas[i] = (*C.gchar)(cd)
		lens[i] = C.gint(len(t.payload))
	}

	ok := C.cs_set_files(
		(*C.GtkClipboard)(unsafe.Pointer(cb.Object.GObject)),
		(**C.gchar)(unsafe.Pointer(&names[0])),
		(**C.gchar)(unsafe.Pointer(&datas[0])),
		(*C.gint)(unsafe.Pointer(&lens[0])),
		C.guint(n),
	)
	if ok == 0 {
		return errors.New("写入文件剪贴板失败")
	}
	return nil
}

// Read 尝试把剪贴板内容读作「一组本地文件」。
//
// 返回空表示当前剪贴板不是文件（调用方继续按文本/图片处理）。必须先问
// 文件、再问文本：文件管理器复制文件时会同时提供 text/uri-list 和一份
// 路径文本，先读文本就会把文件记成一条文本记录——这正是「粘贴出来是
// 路径字符串」的根因。
func Read(cb *gtk.Clipboard) []string {
	if cb == nil || cb.Object == nil || cb.Object.GObject == nil {
		return nil
	}
	for _, name := range []string{fileclip.TargetURIs, fileclip.TargetGnomeCopied} {
		if paths := readTarget(cb, name); len(paths) > 0 {
			return fileclip.Normalize(paths)
		}
	}
	return nil
}

// readTarget 读取单个目标格式并解析成本地路径。
func readTarget(cb *gtk.Clipboard, name string) []string {
	cn := C.CString(name)
	defer C.free(unsafe.Pointer(cn))

	var n C.gint
	data := C.cs_read_target(
		(*C.GtkClipboard)(unsafe.Pointer(cb.Object.GObject)),
		(*C.gchar)(unsafe.Pointer(cn)),
		&n,
	)
	if data == nil || n <= 0 {
		return nil
	}
	defer C.cs_free(unsafe.Pointer(data))
	return fileclip.ParseList(C.GoStringN((*C.char)(unsafe.Pointer(data)), n))
}
