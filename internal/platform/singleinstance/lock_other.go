//go:build !windows && !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package singleinstance

import "os"

// 其他平台（js/wasm、aix 等）没有可移植的文件锁实现：退化为不加锁，
// 仅保证包能编译，单实例语义由调用方所在的平台能力决定。
func lockFile(f *os.File) error { return nil }

func unlockFile(f *os.File) error { return nil }

func isLockBusy(err error) bool { return false }
