// debug.go —— ui 包内的条件调试输出（CLIPSTACK_DEBUG=1 时启用）。
package ui

import (
	"fmt"
	"os"
)

func debugf(format string, args ...interface{}) {
	if os.Getenv("CLIPSTACK_DEBUG") == "" {
		return
	}
	fmt.Fprintf(os.Stderr, "clipstack[ui]: "+format+"\n", args...)
}
