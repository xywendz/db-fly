//go:build !windows && !darwin

package notify

import (
	"io"
	"os"
)

func message(title, text string) {
	_, _ = io.WriteString(os.Stderr, "["+title+"] "+text+"\n")
	_, _ = io.WriteString(os.Stderr, "提示：请确认程序是否已在运行（例如系统托盘或另一个终端窗口）。\n")
}
