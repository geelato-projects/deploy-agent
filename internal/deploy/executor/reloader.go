package executor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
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
	log  *slog.Logger
}

func (s *systemdReloader) Reload(ctx context.Context, _ string) (string, error) {
	args := systemdArgs("restart", s.unit)
	start := time.Now()
	_, err := run(ctx, "", args...)
	if s.log != nil {
		s.log.Debug("systemd command", "action", "restart", "unit", s.unit,
			"duration_ms", time.Since(start).Milliseconds(), "ok", err == nil)
	}
	if err != nil {
		return "", err
	}
	return "restarted " + s.unit, nil
}

func (s *systemdReloader) Stop(ctx context.Context, _ string) error {
	args := systemdArgs("stop", s.unit)
	start := time.Now()
	_, err := run(ctx, "", args...)
	if s.log != nil {
		s.log.Debug("systemd command", "action", "stop", "unit", s.unit,
			"duration_ms", time.Since(start).Milliseconds(), "ok", err == nil)
	}
	return err
}

// systemdArgs 经 sudo 执行 systemctl；sudoers 里只需要放行这一类命令
func systemdArgs(verb, unit string) []string {
	return []string{"sudo", "-n", "systemctl", verb, unit}
}

// dockerReloader 交给 docker compose：compose 文件随 release 走，镜像用 digest 锁定。
// env 来自 recipe.env，传给 docker compose 子进程用于 compose 文件中的 ${VAR} 插值。
type dockerReloader struct {
	app         string
	composeFile string
	env         []string
	log         *slog.Logger
}

func (d *dockerReloader) Reload(ctx context.Context, appDir string) (string, error) {
	// 先把镜像拉到本地，缩短旧容器停止到新容器启动之间的空窗
	for _, verbs := range [][]string{{"pull"}, {"up", "-d", "--remove-orphans"}} {
		args := dockerArgs(d.app, d.composeFile, verbs...)
		start := time.Now()
		_, err := runWithEnv(ctx, appDir, d.env, args...)
		if d.log != nil {
			d.log.Debug("docker compose command", "app", d.app, "verb", strings.Join(verbs, " "),
				"args", args, "dir", appDir, "duration_ms", time.Since(start).Milliseconds(), "ok", err == nil)
		}
		if err != nil {
			return "", err
		}
	}
	return "docker compose up to date", nil
}

func (d *dockerReloader) Stop(ctx context.Context, appDir string) error {
	args := dockerArgs(d.app, d.composeFile, "stop")
	start := time.Now()
	_, err := runWithEnv(ctx, appDir, d.env, args...)
	if d.log != nil {
		d.log.Debug("docker compose command", "app", d.app, "verb", "stop", "args", args, "dir", appDir,
			"duration_ms", time.Since(start).Milliseconds(), "ok", err == nil)
	}
	return err
}

func dockerArgs(app, composeFile string, verbs ...string) []string {
	return append([]string{"docker", "compose", "-p", app, "-f", filepath.Join("current", composeFile)}, verbs...)
}

// stopTimeout 等待应用进程优雅退出的最长时间
const stopTimeout = 30 * time.Second

// run 执行一条命令，argv[0] 是程序名；失败时把输出尾部带进错误信息
func run(ctx context.Context, dir string, argv ...string) (string, error) {
	return runWithEnv(ctx, dir, nil, argv...)
}

// runWithEnv 同 run，并将 KEY=VALUE 追加到子进程环境（同名 key 覆盖继承环境）。
func runWithEnv(ctx context.Context, dir string, env []string, argv ...string) (string, error) {
	if len(argv) == 0 {
		return "", errors.New("run: empty command")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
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

// envList 将 recipe.env 转为排序稳定的 KEY=VALUE 列表（构建子进程环境用）。
func envList(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+env[k])
	}
	return out
}
