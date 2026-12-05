//go:build windows

package singleinstance

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// lockOffset 是加锁的字节偏移。LockFileEx 是强制锁：被锁区间内的读写会被其他进程
// 拒绝，且该区间不需要真实存在于文件中。锁文件保持 0 字节、锁在很靠后的偏移上，
// 任何按文件大小读取的外部工具（cat、备份、杀软扫描）都不会碰到锁区间。
const lockOffset = 1 << 20

// lockFile 用 LockFileEx 对锁文件加独占锁，失败立即返回（不阻塞等待）。
func lockFile(f *os.File) error {
	return windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &windows.Overlapped{Offset: lockOffset})
}

func unlockFile(f *os.File) error {
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &windows.Overlapped{Offset: lockOffset})
}

// isLockBusy 判断加锁失败是否因为别的进程已持锁。
func isLockBusy(err error) bool {
	return errors.Is(err, windows.ERROR_LOCK_VIOLATION) ||
		errors.Is(err, windows.ERROR_IO_PENDING) ||
		errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}
