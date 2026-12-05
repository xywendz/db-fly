//go:build darwin

package notify

import (
	"io"
	"os"
	"os/exec"
	"strings"
)

// message 用 osascript 弹系统提醒：从 Finder/Dock 启动的 .app 没有终端，stderr 不可见。
func message(title, text string) {
	script := "display alert \"" + escape(title) + "\" message \"" + escape(text) +
		"\" as informational buttons {\"好\"} default button 1"
	if err := exec.Command("osascript", "-e", script).Run(); err != nil {
		writeStderr(title, text)
	}
}

// escape 转义 AppleScript 字符串里的反斜杠与双引号，并压平换行。
func escape(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return strings.ReplaceAll(s, "\n", "\\n")
}

func writeStderr(title, text string) {
	_, _ = io.WriteString(os.Stderr, "["+title+"] "+text+"\n")
}
