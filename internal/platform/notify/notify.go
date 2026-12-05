// Package notify 在不依赖 GUI 框架的前提下，向用户提示「启动期」的阻断性信息。
//
// 典型场景：单实例校验发现已有进程在运行，此时 Wails 应用尚未创建、窗口还不存在，
// 只能走系统级提示：Windows/macOS 弹原生对话框，其他平台写 stderr（由终端或日志承接）。
package notify

// Message 弹出一个信息提示框并阻塞到用户确认。
func Message(title, text string) { message(title, text) }
