package executor

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/geelato/deploy-agent/internal/deploy/artifact"

	"github.com/geelato/deploy-agent/internal/deploy/api"
)

// processReloader 由 Agent 自己拉起并管理应用进程。
// 支持的运行方式：java（$JVM_OPTS -jar current/<jar>）、node（node current/<entry>）、
// go（直接执行 current/<entry> 可执行文件）。命令按固定模板拼出，recipe 里没有 shell 字符串。
type processReloader struct {
	job *api.Job
	// runtime 为 java / node / go；配置未写时按 java 处理
	runtime string
	// bin 是 java/node 运行时可执行文件；go 直接执行 release 里的 entry
	bin string
	// image 应用进程的镜像名，停止前用来确认 pid 没有被别的进程复用
	image   string
	secrets []string
	log     *slog.Logger
}

func newProcessReloader(job *api.Job, opt Options, log *slog.Logger) *processReloader {
	if log == nil {
		log = slog.Default()
	}
	rt := job.Recipe.Host.EffectiveRuntime()
	r := &processReloader{job: job, runtime: rt, log: log}
	switch rt {
	case api.RuntimeJava:
		javaBin := opt.JavaBin
		if javaBin == "" {
			javaBin = "java"
		}
		r.bin = resolveExecutable(javaBin)
		r.image = filepath.Base(r.bin)
	case api.RuntimeNode:
		r.bin = resolveExecutable("node")
		r.image = filepath.Base(r.bin)
	case api.RuntimeGo:
		r.image = filepath.Base(job.Recipe.Host.Entry)
	}
	return r
}

func resolveExecutable(name string) string {
	if resolved, err := exec.LookPath(name); err == nil {
		return resolved
	}
	return name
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
	r.log.Debug("process stop", "app", r.job.App, "pid", pid, "runtime", r.runtime, "image", r.image, "app_dir", appDir)
	if err := stopPID(ctx, pid, r.image); err != nil {
		return err
	}
	return os.Remove(pidFile(appDir))
}

func (r *processReloader) start(appDir string) (string, error) {
	cur := filepath.Join(appDir, "current")
	env, secrets, err := childEnv(cur, r.job.Recipe.EnvFiles, r.job.Recipe.Env)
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

	// 应用以 shared 为工作目录启动，release 路径必须先转为绝对路径，
	// 否则相对的 cur（<appDir>/current）在 cmd.Dir 变化后会指向错误的位置。
	absCur, err := filepath.Abs(cur)
	if err != nil {
		return "", err
	}

	var cmd *exec.Cmd
	// 不用 CommandContext：应用进程不能随任务上下文一起结束
	switch r.runtime {
	case api.RuntimeJava:
		jvmArgs := jvmOpts(env)
		jarPath := filepath.Join(absCur, r.job.Recipe.Host.Jar)
		r.log.Debug("process start", "app", r.job.App, "job", r.job.ID, "runtime", r.runtime, "java_bin", r.bin,
			"jar", jarPath, "jvm_opts", r.redactAll(jvmArgs), "working_dir", shared)
		cmd = exec.Command(r.bin, append(jvmArgs, "-jar", jarPath)...)
	case api.RuntimeNode:
		entry := filepath.Join(absCur, r.job.Recipe.Host.Entry)
		r.log.Debug("process start", "app", r.job.App, "job", r.job.ID, "runtime", r.runtime, "node_bin", r.bin,
			"entry", entry, "working_dir", shared)
		cmd = exec.Command(r.bin, entry)
	case api.RuntimeGo:
		entry := filepath.Join(absCur, r.job.Recipe.Host.Entry)
		r.log.Debug("process start", "app", r.job.App, "job", r.job.ID, "runtime", r.runtime,
			"entry", entry, "working_dir", shared)
		cmd = exec.Command(entry)
	default:
		return "", fmt.Errorf("unsupported process runtime %q", r.runtime)
	}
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
	r.log.Debug("process started", "app", r.job.App, "runtime", r.runtime, "pid", pid)
	return fmt.Sprintf("pid %d started", pid), nil
}

// redactAll 返回打了密钥码的副本，避免 JVM 参数等日志泄露 env_files 的取值
func (r *processReloader) redactAll(values []string) []string {
	out := make([]string, len(values))
	for i, value := range values {
		for _, secret := range r.secrets {
			if len(secret) >= 4 {
				value = strings.ReplaceAll(value, secret, "***")
			}
		}
		out[i] = value
	}
	return out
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

// childEnv 汇总应用进程的环境变量，优先级从低到高：
// 制品内 run.env（公开默认值） < recipe.env（任务声明的公开变量） < recipe.env_files（密钥文件，后者覆盖前者）。
// 只把 env_files 中的取值视为密钥，供日志脱敏；recipe.env 会出现在任务协议/归档中，不能放密钥。
// 相同 key 后者覆盖前者，最终按 key 排序输出，保证启动环境与日志稳定。
func childEnv(cur string, envFiles []string, taskEnv map[string]string) (env, secrets []string, err error) {
	values := make(map[string]string)

	runEnvPath := filepath.Join(cur, artifact.EnvFile)
	if data, readErr := os.ReadFile(runEnvPath); readErr == nil {
		kv, parseErr := artifact.ParseEnv(data)
		if parseErr != nil {
			return nil, nil, fmt.Errorf("%s: %w", runEnvPath, parseErr)
		}
		for _, e := range kv {
			values[e.Key] = e.Value
		}
	} else if !os.IsNotExist(readErr) {
		return nil, nil, readErr
	}

	for k, v := range taskEnv {
		values[k] = v
	}

	for _, src := range envFiles {
		data, readErr := os.ReadFile(src)
		if readErr != nil {
			return nil, nil, readErr
		}
		kv, parseErr := artifact.ParseEnv(data)
		if parseErr != nil {
			return nil, nil, fmt.Errorf("%s: %w", src, parseErr)
		}
		for _, e := range kv {
			values[e.Key] = e.Value
			secrets = append(secrets, e.Value)
		}
	}

	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	env = make([]string, 0, len(keys))
	for _, k := range keys {
		env = append(env, k+"="+values[k])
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
