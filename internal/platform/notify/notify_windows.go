//go:build windows

package notify

import (
	"io"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32          = windows.NewLazySystemDLL("user32.dll")
	procMessageBoxW = user32.NewProc("MessageBoxW")
)

// MessageBox 样式位：仅确定按钮 + 信息图标 + 置顶 + 抢前台。
const (
	mbOK            = 0x00000000
	mbIconInfo      = 0x00000040
	mbSetForeground = 0x00010000
	mbTopMost       = 0x00040000
)

// message 用原生 MessageBoxW 弹窗：进程刚启动、尚无窗口和消息循环也能工作。
func message(title, text string) {
	t, errT := windows.UTF16PtrFromString(title)
	b, errB := windows.UTF16PtrFromString(text)
	if errT != nil || errB != nil {
		writeStderr(title, text)
		return
	}
	// MessageBoxW 返回 0 表示失败（点"确定"返回 IDOK=1）。
	ret, _, _ := procMessageBoxW.Call(0,
		uintptr(unsafe.Pointer(b)), uintptr(unsafe.Pointer(t)),
		uintptr(mbOK|mbIconInfo|mbSetForeground|mbTopMost))
	if ret == 0 {
		writeStderr(title, text)
	}
}

// writeStderr 在弹窗失败时兜底输出，避免提示丢失。
func writeStderr(title, text string) {
	_, _ = io.WriteString(os.Stderr, "["+title+"] "+text+"\n")
}
