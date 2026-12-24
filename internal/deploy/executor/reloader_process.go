package executor

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/geelato/deploy-agent/internal/deploy/artifact"

	"github.com/geelato/deploy-agent/internal/deploy/api"
)

// processReloader 由 Agent 自己拉起并管理应用进程：java $JVM_OPTS -jar current/<jar>。
// 适合开发机和尚未接入 systemd 的机器。命令按固定模板拼出，recipe 里没有 shell 字符串。
type processReloader struct {
	job     *api.Job
	javaBin string
	// image 应用进程的镜像名，停止前用来确认 pid 没有被别的进程复用
	image   string
	secrets []string
	log     *slog.Logger
}

func newProcessReloader(job *api.Job, opt Options, log *slog.Logger) *processReloader {
	javaBin := opt.JavaBin
	image := filepath.Base(javaBin)
	if resolved, err := exec.LookPath(javaBin); err == nil {
		javaBin = resolved
		image = filepath.Base(resolved)
	}
	if log == nil {
		log = slog.Default()
	}
	return &processReloader{job: job, javaBin: javaBin, image: image, log: log}
}

func (r *processReloader) Reload(ctx context.Context, appDir string) (string, error) {
	if err := r.Stop(ctx, appDir); err != nil {
		return "", err
	}
	return r.start(appDir)
}

func (r *processReloader) Stop(ctx context.Context, appDir string) error {
	pid, err := readPid(pidFile(appDir))
	if err != nil || pid <= 0 {
		r.log.Debug("process stop skipped: no pid", "app", r.job.App, "app_dir", appDir)
		return err
	}
	r.log.Debug("process stop", "app", r.job.App, "pid", pid, "image", r.image, "app_dir", appDir)
	if err := stopPID(ctx, pid, r.image); err != nil {
		return err
	}
	return os.Remove(pidFile(appDir))
}

func (r *processReloader) start(appDir string) (string, error) {
	cur := filepath.Join(appDir, "current")
	env, secrets, err := childEnv(cur, r.job.Recipe.EnvFiles)
	if err != nil {
		return "", err
	}
	r.secrets = secrets

	shared := filepath.Join(appDir, "shared")
	logDir, runDir := filepath.Join(shared, "logs"), filepath.Join(shared, "run")
	for _, d := range []string{logDir, runDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return "", err
		}
	}
	out, err := os.OpenFile(filepath.Join(logDir, "app.out"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return "", err
	}
	defer out.Close()

	// 不用 CommandContext：应用进程不能随任务上下文一起结束
	jvmArgs := jvmOpts(env)
	jarPath := filepath.Join(cur, r.job.Recipe.Host.Jar)
	logOpts := make([]string, len(jvmArgs))
	copy(logOpts, jvmArgs)
	for i, opt := range logOpts {
		for _, secret := range r.secrets {
			if len(secret) >= 4 {
				opt = strings.ReplaceAll(opt, secret, "***")
			}
		}
		logOpts[i] = opt
	}
	r.log.Debug("process start", "app", r.job.App, "job", r.job.ID, "java_bin", r.javaBin,
		"jar", jarPath, "jvm_opts", logOpts, "working_dir", shared)
	cmd := exec.Command(r.javaBin, append(jvmArgs, "-jar", jarPath)...)
	cmd.Dir = shared
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout = out
	cmd.Stderr = out
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return "", err
	}
	go func() { _ = cmd.Wait() }() // 回收退出状态，避免僵尸进程

	pid := cmd.Process.Pid
	if err := os.WriteFile(pidFile(appDir), []byte(strconv.Itoa(pid)+"\n"), 0o644); err != nil {
		return "", err
	}
	r.log.Debug("process started", "app", r.job.App, "pid", pid, "jar", jarPath)
	return fmt.Sprintf("pid %d started", pid), nil
}

func pidFile(appDir string) string {
	return filepath.Join(appDir, "shared", "run", "app.pid")
}

func readPid(path string) (int, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0, nil // 损坏的 pid 文件视作没有进程
	}
	return pid, nil
}

// childEnv 汇总应用进程的环境变量：先 release 里的 run.env，再是 recipe 的 env_files（后者覆盖前者）
func childEnv(cur string, envFiles []string) (env, secrets []string, err error) {
	sources := append([]string{filepath.Join(cur, artifact.EnvFile)}, envFiles...)
	for i, src := range sources {
		data, err := os.ReadFile(src)
		if i == 0 && os.IsNotExist(err) {
			continue // 制品可以不带 run.env
		}
		if err != nil {
			return nil, nil, err
		}
		kv, err := artifact.ParseEnv(data)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", src, err)
		}
		for _, e := range kv {
			env = append(env, e.Key+"="+e.Value)
			if i > 0 {
				secrets = append(secrets, e.Value)
			}
		}
	}
	return env, secrets, nil
}

func jvmOpts(env []string) []string {
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == "JVM_OPTS" {
			return strings.Fields(v)
		}
	}
	return nil
}
