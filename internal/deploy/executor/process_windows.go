//go:build windows

package executor

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// detachedProcess 是 Windows 的 DETACHED_PROCESS 创建标志，标准库 syscall 没有导出它
const detachedProcess = 0x00000008

// detach 让应用进程脱离 Agent：独立进程组、没有控制台。Agent 退出后应用继续运行。
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP | detachedProcess,
		HideWindow:    true,
	}
}

// stopPID 强制结束进程。Windows 上没有 SIGTERM，应用得不到优雅停机。
func stopPID(ctx context.Context, pid int, image string) error {
	if !processMatches(pid, image) {
		return nil
	}
	out, err := exec.CommandContext(ctx, "taskkill", "/PID", strconv.Itoa(pid), "/T", "/F").CombinedOutput()
	if err != nil && processMatches(pid, image) {
		return fmt.Errorf("taskkill %d: %w: %s", pid, err, out)
	}
	return nil
}

// processMatches 报告 pid 是否仍然存在且镜像名是 image，避免误杀被系统复用的 pid
func processMatches(pid int, image string) bool {
	out, err := exec.Command("tasklist", "/FI", "PID eq "+strconv.Itoa(pid), "/FO", "CSV", "/NH").Output()
	if err != nil {
		return false
	}
	name, _, _ := strings.Cut(strings.TrimSpace(string(out)), ",")
	return strings.Trim(name, `"`) == image
}
