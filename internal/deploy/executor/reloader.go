package executor

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// reloader 让应用按 current 指向的版本重新运行
type reloader interface {
	Reload(ctx context.Context, appDir string) (string, error)
	Stop(ctx context.Context, appDir string) error
}

// systemdReloader 交给 systemd：unit 的 ExecStart 指向 current，重启即切换版本
type systemdReloader struct {
	unit string
}

func (s *systemdReloader) Reload(ctx context.Context, _ string) (string, error) {
	if _, err := run(ctx, "", systemdArgs("restart", s.unit)...); err != nil {
		return "", err
	}
	return "restarted " + s.unit, nil
}

func (s *systemdReloader) Stop(ctx context.Context, _ string) error {
	_, err := run(ctx, "", systemdArgs("stop", s.unit)...)
	return err
}

// systemdArgs 经 sudo 执行 systemctl；sudoers 里只需要放行这一类命令
func systemdArgs(verb, unit string) []string {
	return []string{"sudo", "-n", "systemctl", verb, unit}
}

// dockerReloader 交给 docker compose：compose 文件随 release 走，镜像用 digest 锁定
type dockerReloader struct {
	app         string
	composeFile string
}

func (d *dockerReloader) Reload(ctx context.Context, appDir string) (string, error) {
	// 先把镜像拉到本地，缩短旧容器停止到新容器启动之间的空窗
	for _, verbs := range [][]string{{"pull"}, {"up", "-d", "--remove-orphans"}} {
		if _, err := run(ctx, appDir, dockerArgs(d.app, d.composeFile, verbs...)...); err != nil {
			return "", err
		}
	}
	return "docker compose up to date", nil
}

func (d *dockerReloader) Stop(ctx context.Context, appDir string) error {
	_, err := run(ctx, appDir, dockerArgs(d.app, d.composeFile, "stop")...)
	return err
}

func dockerArgs(app, composeFile string, verbs ...string) []string {
	return append([]string{"docker", "compose", "-p", app, "-f", filepath.Join("current", composeFile)}, verbs...)
}

// stopTimeout 等待应用进程优雅退出的最长时间
const stopTimeout = 30 * time.Second

// run 执行一条命令，argv[0] 是程序名；失败时把输出尾部带进错误信息
func run(ctx context.Context, dir string, argv ...string) (string, error) {
	if len(argv) == 0 {
		return "", errors.New("run: empty command")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		text := strings.TrimSpace(string(out))
		if len(text) > 400 {
			text = "..." + text[len(text)-400:]
		}
		return string(out), fmt.Errorf("%s: %w: %s", strings.Join(argv, " "), err, text)
	}
	return string(out), nil
}
