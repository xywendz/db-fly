package singleinstance

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// 子进程辅助测试用的环境变量：让同一个测试二进制以"持锁进程"身份运行。
const (
	helperEnv    = "DBFLY_SINGLEINSTANCE_HELPER"
	helperDirEnv = "DBFLY_SINGLEINSTANCE_DIR"
)

// TestHelperHoldLock 不是普通测试：仅在 TestCrossProcessExclusive 拉起的子进程里
// 真正取锁、报告 READY，然后阻塞到 stdin 关闭才释放退出。
func TestHelperHoldLock(t *testing.T) {
	if os.Getenv(helperEnv) != "1" {
		t.Skip("仅作为跨进程互斥测试的子进程运行")
	}
	lock, err := Acquire(os.Getenv(helperDirEnv))
	if err != nil {
		fmt.Printf("ACQUIRE-ERROR %v\n", err)
		os.Exit(2)
	}
	fmt.Println("READY")
	_, _ = io.Copy(io.Discard, os.Stdin)
	_ = lock.Release()
	os.Exit(0)
}

// TestCrossProcessExclusive 验证真正的跨进程互斥：另一个进程持锁时本进程取锁失败，
// 且提示里带的是对方 PID；对方退出后本进程可立即取锁（锁由内核释放，无残留死锁）。
func TestCrossProcessExclusive(t *testing.T) {
	if os.Getenv(helperEnv) == "1" {
		t.Skip("helper 子进程不跑父测试")
	}
	dir := t.TempDir()

	cmd := exec.Command(os.Args[0], "-test.run=TestHelperHoldLock")
	cmd.Env = append(os.Environ(), helperEnv+"=1", helperDirEnv+"="+dir)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("创建子进程 stdin 失败: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("创建子进程 stdout 失败: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动子进程失败: %v", err)
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	}()

	ready := false
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.Contains(line, "ACQUIRE-ERROR") {
			t.Fatalf("子进程取锁失败: %s", line)
		}
		if strings.Contains(line, "READY") {
			ready = true
			break
		}
	}
	if !ready {
		t.Fatalf("子进程未就绪: %v", scanner.Err())
	}

	_, err = Acquire(dir)
	var running *RunningError
	if !errors.As(err, &running) {
		t.Fatalf("子进程持锁时本进程应判定为已有实例，实际: %v", err)
	}
	if running.PID != cmd.Process.Pid {
		t.Fatalf("提示中的 PID 应为子进程 %d，实际 %d", cmd.Process.Pid, running.PID)
	}

	// 通知子进程退出：锁随进程消失由内核释放。
	if err := stdin.Close(); err != nil {
		t.Fatalf("关闭子进程 stdin 失败: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("子进程异常退出: %v", err)
	}

	lock, err := Acquire(dir)
	if err != nil {
		t.Fatalf("子进程退出后应能取锁: %v", err)
	}
	_ = lock.Release()
}

// TestSecondAcquireReportsRunning 验证同一目录第二次取锁会被判定为"已有实例"。
func TestSecondAcquireReportsRunning(t *testing.T) {
	dir := t.TempDir()
	first, err := Acquire(dir)
	if err != nil {
		t.Fatalf("首次取锁应成功: %v", err)
	}
	defer func() { _ = first.Release() }()

	if _, err := Acquire(dir); err == nil {
		t.Fatal("第二次取锁应当失败")
	} else if !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("错误应可用 errors.Is 判定为 ErrAlreadyRunning，实际: %v", err)
	} else {
		var running *RunningError
		if !errors.As(err, &running) {
			t.Fatalf("错误应可断言为 *RunningError，实际: %T", err)
		}
		if running.PID != os.Getpid() {
			t.Fatalf("提示中的 PID 应为当前进程 %d，实际 %d", os.Getpid(), running.PID)
		}
		if running.LockPath != filepath.Join(dir, LockFileName) {
			t.Fatalf("锁文件路径不符: %s", running.LockPath)
		}
		if running.Prompt() == "" {
			t.Fatal("提示文案不应为空")
		}
	}
}

// TestReleaseAllowsReacquire 验证释放后同一目录可以再次取锁。
func TestReleaseAllowsReacquire(t *testing.T) {
	dir := t.TempDir()
	first, err := Acquire(dir)
	if err != nil {
		t.Fatalf("首次取锁应成功: %v", err)
	}
	if err := first.Release(); err != nil {
		t.Fatalf("释放锁失败: %v", err)
	}
	// 重复释放必须安全。
	if err := first.Release(); err != nil {
		t.Fatalf("重复释放应安全: %v", err)
	}

	second, err := Acquire(dir)
	if err != nil {
		t.Fatalf("释放后应能再次取锁: %v", err)
	}
	defer func() { _ = second.Release() }()
}

// TestAcquireCreatesDataDir 验证数据目录不存在时按需创建。
func TestAcquireCreatesDataDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "data")
	lock, err := Acquire(dir)
	if err != nil {
		t.Fatalf("取锁应自动创建数据目录: %v", err)
	}
	defer func() { _ = lock.Release() }()

	if _, err := os.Stat(filepath.Join(dir, LockFileName)); err != nil {
		t.Fatalf("锁文件应存在: %v", err)
	}
}

// TestAcquireEmptyDir 验证空目录被拒绝。
func TestAcquireEmptyDir(t *testing.T) {
	if _, err := Acquire("  "); err == nil {
		t.Fatal("空目录应返回错误")
	}
}
