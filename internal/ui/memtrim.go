package ui

/*
#include <malloc.h>
static void cs_malloc_trim(void) { malloc_trim(0); }
*/
import "C"

// trimMalloc 让 glibc 把空闲的 arena 页归还内核。
//
// malloc 释放的内存默认留在进程的 arena 里复用，RSS 不会因此下降：
// 面板关闭后控件树虽然已经 Destroy，但那 1–2MB 仍算在进程头上。
// malloc_trim(0) 会把堆顶的空闲页 munmap 回去。
//
// 必须在 GTK 主线程调用（面板隐藏后的空闲回调里），与正在进行的
// 分配/释放串行执行。
func trimMalloc() {
	C.cs_malloc_trim()
}
