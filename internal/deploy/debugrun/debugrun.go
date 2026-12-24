// Package debugrun 实现 Agent 调试模式：直接执行指定目录里的 job.json，
// 跳过签名、过期时间与角色限制，不连接面板、不写生产本地任务库与身份文件。
//
// 约定目录结构：
//
//	<dir>/job.json       输入：严格校验的任务协议（signature/exp 可为空）
//	<dir>/artifact.tar.gz 可选：任务使用的本地制品
//	<dir>/agent.log      输出：Agent 自身处理日志（每次执行覆盖）
//	<dir>/task.log       输出：任务执行日志（每次执行覆盖）
//	<dir>/result.json    输出：执行结果（与上报面板的 CompleteResult 一致）
package debugrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/geelato/deploy-agent/internal/deploy/api"
	agentaudit "github.com/geelato/deploy-agent/internal/deploy/audit"
	"github.com/geelato/deploy-agent/internal/deploy/config"
	"github.com/geelato/deploy-agent/internal/deploy/executor"
	"github.com/geelato/deploy-agent/internal/deploy/jobstore"
	opssvc "github.com/geelato/deploy-agent/internal/deploy/ops"
)

// Options 可替换的执行入口，主要用于测试
type Options struct {
	// Execute 替换真实执行器（部署/卸载/运维）
	Execute func(ctx context.Context, job *api.Job, rep executor.Reporter) api.CompleteRequest
	// Open 替换本地制品打开函数
	Open func(ctx context.Context, job *api.Job) (io.ReadCloser, error)
}

// Run 以调试模式执行 dir/job.json，返回最终结果并写出日志与 result.json。
// 任务执行失败仍会正常返回结果与 nil error；只有目录/协议/文件读写错误才返回 error。
func Run(ctx context.Context, cfg *config.Config, dir string, log *slog.Logger) (api.CompleteRequest, error) {
	return RunWith(ctx, cfg, dir, log, Options{})
}

// RunWith 同 Run，可注入测试用执行器与制品来源。
func RunWith(ctx context.Context, cfg *config.Config, dir string, log *slog.Logger, opt Options) (api.CompleteRequest, error) {
	var zero api.CompleteRequest
	if cfg == nil {
		return zero, errors.New("debug: config is nil")
	}
	if log == nil {
		log = slog.Default()
	}
	if strings.TrimSpace(dir) == "" {
		return zero, errors.New("debug: --dir is required")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return zero, fmt.Errorf("debug: resolve job dir: %w", err)
	}
	local := *cfg
	cfg = &local
	if err := cfg.Validate(); err != nil {
		return zero, fmt.Errorf("debug: invalid config: %w", err)
	}

	rawJob, err := os.ReadFile(filepath.Join(absDir, jobstore.JobFile))
	if err != nil {
		return zero, fmt.Errorf("debug: read %s: %w", filepath.Join(absDir, jobstore.JobFile), err)
	}
	job, err := api.DecodeDebugJob(rawJob)
	if err != nil {
		return zero, fmt.Errorf("debug: %w", err)
	}

	jd, err := jobstore.OpenExisting(absDir)
	if err != nil {
		return zero, fmt.Errorf("debug: %w", err)
	}
	defer func() {
		if err := jd.Close(); err != nil {
			log.Warn("close debug job dir failed", "dir", absDir, "err", err)
		}
	}()

	log.Warn("DEBUG MODE enabled: signature, expiry and role checks are skipped; panel is not contacted",
		"job", job.ID, "type", job.Type, "dir", absDir, "roles", cfg.Agent.Roles)
	agentLog(jd, log, "WARN DEBUG MODE: signature, expiry and role checks are skipped")
	agentLog(jd, log, "INFO debug job loaded id=%s type=%s app=%s version=%s attempt=%d signature_ignored=true exp_ignored=true roles_ignored=true",
		job.ID, job.Type, job.App, job.Version, job.Attempt)

	rep := &debugReporter{log: log, jd: jd, jobID: job.ID}
	agentLog(jd, log, "INFO job execution started type=%s", job.Type)

	if absApps, err := filepath.Abs(cfg.Paths.AppsRoot); err == nil {
		cfg.Paths.AppsRoot = absApps
	}
	if absSecrets, err := filepath.Abs(cfg.Paths.SecretsDir); err == nil {
		cfg.Paths.SecretsDir = absSecrets
	}

	var res api.CompleteRequest
	if opt.Execute != nil {
		res = opt.Execute(ctx, job, rep)
	} else {
		res = execute(ctx, cfg, absDir, job, rep, opt, log)
	}
	if res.Status == "" {
		res.Status = api.StatusFailed
	}
	now := time.Now().UnixMilli()
	if res.StartedAt == 0 {
		res.StartedAt = now
	}
	if res.FinishedAt == 0 {
		res.FinishedAt = now
	}
	agentLog(jd, log, "INFO job execution finished status=%s error=%q", res.Status, res.Error)

	if err := jd.WriteResult(&res); err != nil {
		log.Error("write result.json failed", "job", job.ID, "dir", absDir, "err", err)
		return res, fmt.Errorf("debug: write %s: %w", filepath.Join(absDir, jobstore.ResultFile), err)
	}
	agentLog(jd, log, "INFO result.json written status=%s", res.Status)
	log.Info("debug job finished", "job", job.ID, "type", job.Type, "status", res.Status,
		"error", res.Error, "dir", absDir)
	return res, nil
}

func execute(
	ctx context.Context,
	cfg *config.Config,
	jobDir string,
	job *api.Job,
	rep executor.Reporter,
	opt Options,
	log *slog.Logger,
) api.CompleteRequest {
	open := opt.Open
	if open == nil {
		open = localArtifactOpener(jobDir)
	}
	timeout := time.Duration(cfg.Runtime.JobTimeoutSec) * time.Second
	switch job.Type {
	case api.TypeOps:
		return executeOps(ctx, cfg, job, rep, timeout, log)
	case api.TypeUninstall:
		ex := executor.New(executor.Options{
			AppsRoot:   cfg.Paths.AppsRoot,
			SecretsDir: cfg.Paths.SecretsDir,
			JavaBin:    cfg.Runtime.JavaBin,
			JobTimeout: timeout,
			Open:       open,
		}, log)
		return ex.RunUninstall(ctx, job, rep)
	default:
		ex := executor.New(executor.Options{
			AppsRoot:   cfg.Paths.AppsRoot,
			SecretsDir: cfg.Paths.SecretsDir,
			JavaBin:    cfg.Runtime.JavaBin,
			JobTimeout: timeout,
			Open:       open,
		}, log)
		return ex.Run(ctx, job, rep)
	}
}

func executeOps(
	ctx context.Context,
	cfg *config.Config,
	job *api.Job,
	rep executor.Reporter,
	timeout time.Duration,
	log *slog.Logger,
) api.CompleteRequest {
	fail := func(err error) api.CompleteRequest {
		now := time.Now().UnixMilli()
		return api.CompleteRequest{Status: api.StatusFailed, Error: err.Error(), StartedAt: now, FinishedAt: now}
	}
	// 调试模式不写生产 audit.db，临时库只用于本次执行，结束后删除
	tmp, err := os.MkdirTemp("", "geelato-agent-debug-audit-")
	if err != nil {
		return fail(fmt.Errorf("debug ops: create temp audit dir: %w", err))
	}
	defer os.RemoveAll(tmp)
	al, err := agentaudit.NewLogger(filepath.Join(tmp, "audit.db"), log)
	if err != nil {
		return fail(fmt.Errorf("debug ops: open audit log: %w", err))
	}
	defer al.Close()

	svc, err := opssvc.NewService(cfg.Ops, al, opssvc.Options{JobTimeout: timeout}, log)
	if err != nil {
		return fail(fmt.Errorf("debug ops: init service: %w", err))
	}
	return svc.Run(ctx, job, rep)
}

// localArtifactOpener 解析调试任务的 artifact.download_url：
// http(s):// 直接下载；file:// 读取本地文件；绝对路径直接打开；相对路径基于任务目录解析。
func localArtifactOpener(jobDir string) func(ctx context.Context, job *api.Job) (io.ReadCloser, error) {
	return func(ctx context.Context, job *api.Job) (io.ReadCloser, error) {
		loc := strings.TrimSpace(job.Artifact.DownloadURL)
		if loc == "" {
			return nil, errors.New("artifact.download_url is empty")
		}
		lower := strings.ToLower(loc)
		if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, loc, nil)
			if err != nil {
				return nil, err
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return nil, err
			}
			if resp.StatusCode != http.StatusOK {
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
				resp.Body.Close()
				return nil, fmt.Errorf("download %s: %d %s", loc, resp.StatusCode, strings.TrimSpace(string(body)))
			}
			return resp.Body, nil
		}

		local, err := localArtifactPath(jobDir, loc)
		if err != nil {
			return nil, err
		}
		f, err := os.Open(local)
		if err != nil {
			return nil, err
		}
		info, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, err
		}
		if info.IsDir() {
			f.Close()
			return nil, fmt.Errorf("artifact path %s is a directory", local)
		}
		return f, nil
	}
}

func localArtifactPath(jobDir, loc string) (string, error) {
	lower := strings.ToLower(loc)
	if strings.HasPrefix(lower, "file://") {
		u, err := url.Parse(loc)
		if err != nil {
			return "", fmt.Errorf("invalid file URL %q: %w", loc, err)
		}
		if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
			return "", fmt.Errorf("file URL %q with a remote host is not supported", loc)
		}
		p, err := url.PathUnescape(u.Path)
		if err != nil {
			return "", fmt.Errorf("invalid file URL %q: %w", loc, err)
		}
		if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && p[2] == ':' {
			p = p[1:]
		}
		if p == "" {
			return "", fmt.Errorf("file URL %q has no path", loc)
		}
		return filepath.FromSlash(p), nil
	}
	if filepath.IsAbs(loc) {
		return loc, nil
	}
	p := filepath.Join(jobDir, filepath.FromSlash(loc))
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("resolve artifact path %q: %w", loc, err)
	}
	rel, err := filepath.Rel(jobDir, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("relative artifact path %q escapes the job directory", loc)
	}
	return abs, nil
}

func agentLog(jd *jobstore.Dir, log *slog.Logger, format string, args ...any) {
	if err := jd.Agentf(format, args...); err != nil {
		log.Warn("write agent.log failed", "dir", jd.Path(), "err", err)
	}
}

func taskLog(jd *jobstore.Dir, log *slog.Logger, line string) {
	if err := jd.Task(line); err != nil {
		log.Warn("write task.log failed", "dir", jd.Path(), "err", err)
	}
}

// debugReporter 只写任务目录 task.log 与进程日志，不上报面板、不写本地任务库
type debugReporter struct {
	log   *slog.Logger
	jd    *jobstore.Dir
	jobID string
}

func (r *debugReporter) Event(stage, status, message string) {
	r.log.Info("stage", "job", r.jobID, "stage", stage, "status", status, "message", message)
	taskLog(r.jd, r.log, fmt.Sprintf("stage=%s status=%s message=%s", stage, status, message))
}

func (r *debugReporter) Log(line string) {
	taskLog(r.jd, r.log, line)
}
