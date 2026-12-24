//go:build unix

package executor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// detach 让应用进程脱离 Agent：自成一个会话。Agent 退出后应用继续运行。
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// stopPID 先发 SIGTERM 并等待优雅退出，超时后发 SIGKILL。应用自成一个进程组，整组一起结束。
func stopPID(ctx context.Context, pid int, image string) error {
	alive, ours := inspect(pid, image)
	if !alive || !ours {
		return nil
	}
	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	deadline := time.Now().Add(stopTimeout)
	for time.Now().Before(deadline) {
		if alive, _ := inspect(pid, image); !alive {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

// inspect 报告进程是否存活、是否是我们的应用（命令行里含镜像名）
func inspect(pid int, image string) (alive, ours bool) {
	err := syscall.Kill(pid, 0)
	if errors.Is(err, syscall.ESRCH) {
		return false, false
	}
	if errors.Is(err, syscall.EPERM) {
		return true, false
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		// 没有 /proc 的系统无法进一步确认
		return true, true
	}
	if len(data) == 0 {
		return false, false // 僵尸进程
	}
	return true, strings.Contains(string(data), image)
}
