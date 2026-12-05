// Package singleinstance 用数据目录下的锁文件保证「同一份用户数据只跑一个进程实例」。
//
// 做法：启动时以独占方式锁住 <数据目录>/instance.lock。锁由操作系统内核维护，
// 进程正常退出、崩溃或被强制结束都会自动释放，因此不会出现残留死锁；后来的进程
// 加锁失败即判定"已有实例在运行"，并通过 *RunningError 带上持有者 PID 等信息。
//
// 锁的粒度是数据目录而非可执行文件：用不同 -data-dir 启动的服务端实例互不影响，
// 而共用同一数据目录的进程必然互斥（同一份 SQLite 配置库本就不该被两个进程并发写）。
//
// 文件分工：instance.lock 只用于加锁、始终保持 0 字节（Windows 的 LockFileEx 是强制锁，
// 锁住的字节区间会连带阻断其他进程的读取，所以不能往里面写内容）；持有者 PID 单独写在
// instance.pid 里，纯文本、任何工具都能读，供重复启动时提示用。
//
// 注意：锁文件本身不删除。若在释放时删除文件，A 解锁并删除后，B 仍可能锁住已删除
// 的旧 inode，而 C 新建同名文件并加锁成功，于是出现两个持有者。保留空锁文件最稳。
package singleinstance

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// LockFileName 是锁文件名（位于数据目录内），只用于加锁，内容始终为空。
	LockFileName = "instance.lock"
	// PIDFileName 记录持锁进程的 PID，纯文本，供提示文案使用。
	PIDFileName = "instance.pid"
)

// ErrAlreadyRunning 是"已有实例在运行"的哨兵错误，可用 errors.Is 判定。
var ErrAlreadyRunning = errors.New("已有实例正在运行")

// RunningError 描述检测到的已运行实例，Err 固定为 ErrAlreadyRunning。
type RunningError struct {
	PID      int    // 已运行实例的进程号；0 表示未能从 PID 文件读到
	LockPath string // 锁文件路径
	Err      error
}

func (e *RunningError) Error() string {
	if e.PID > 0 {
		return fmt.Sprintf("%v（PID %d，锁文件 %s）", e.Err, e.PID, e.LockPath)
	}
	return fmt.Sprintf("%v（锁文件 %s）", e.Err, e.LockPath)
}

// Unwrap 让 errors.Is(err, ErrAlreadyRunning) 成立。
func (e *RunningError) Unwrap() error { return e.Err }

// Prompt 返回面向用户的提示文案（不含各入口自己的操作指引）。
func (e *RunningError) Prompt() string {
	var b strings.Builder
	b.WriteString("已有一个 db-fly 进程正在运行")
	if e.PID > 0 {
		fmt.Fprintf(&b, "（PID %d）", e.PID)
	}
	b.WriteString("。\n\n同一份数据目录只允许运行一个实例，本次启动已取消。")
	return b.String()
}

// Lock 是已持有的实例锁；调用 Release 后本进程可再次 Acquire 同一目录。
type Lock struct {
	path string
	file *os.File
}

// Acquire 在 dir 下取得实例锁。已有实例持锁时返回 *RunningError。
// dir 不存在时按 0700 创建。
func Acquire(dir string) (*Lock, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("实例锁目录为空")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("创建数据目录 %s 失败: %w", dir, err)
	}
	path := filepath.Join(dir, LockFileName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("打开实例锁文件 %s 失败: %w", path, err)
	}
	if err := lockFile(f); err != nil {
		// 加锁失败即视为已有实例；PID 只用于提示，读不到不影响判定。
		pid := readPID(dir)
		_ = f.Close()
		if isLockBusy(err) {
			return nil, &RunningError{PID: pid, LockPath: path, Err: ErrAlreadyRunning}
		}
		return nil, fmt.Errorf("锁定实例锁文件 %s 失败: %w", path, err)
	}
	writePID(dir, os.Getpid())
	return &Lock{path: path, file: f}, nil
}

// Path 返回锁文件路径。
func (l *Lock) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// Release 解锁并关闭句柄；重复调用安全。锁文件保留在磁盘上，见包注释。
func (l *Lock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	unlockErr := unlockFile(f)
	closeErr := f.Close()
	if unlockErr != nil {
		return fmt.Errorf("释放实例锁 %s 失败: %w", l.path, unlockErr)
	}
	if closeErr != nil {
		return fmt.Errorf("关闭实例锁文件 %s 失败: %w", l.path, closeErr)
	}
	return nil
}

// writePID 把持锁进程 PID 原子写入 PID 文件（先写临时文件再改名），
// 避免并发读者读到半截内容。写失败不影响互斥语义，忽略错误。
func writePID(dir string, pid int) {
	target := filepath.Join(dir, PIDFileName)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
		return
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
	}
}

// readPID 从 PID 文件读取持有者 PID；读不到或内容非法时返回 0。
func readPID(dir string) int {
	b, err := os.ReadFile(filepath.Join(dir, PIDFileName))
	if err != nil {
		return 0
	}
	pid, convErr := strconv.Atoi(strings.TrimSpace(string(b)))
	if convErr != nil || pid <= 0 {
		return 0
	}
	return pid
}
