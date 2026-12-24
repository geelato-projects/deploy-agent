// Package executor 在目标机上执行部署任务。
//
// 固定步骤：precheck → download → unpack → switch → reload → healthcheck → cleanup。
// switch 之前的失败没有副作用；之后的失败触发 rollback：指针拨回旧版本并重启。
package executor

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v3/disk"

	"github.com/geelato/deploy-agent/internal/deploy/api"
	"github.com/geelato/deploy-agent/internal/deploy/artifact"
)

// Options 执行器配置
type Options struct {
	AppsRoot   string
	SecretsDir string
	JavaBin    string
	JobTimeout time.Duration
	// Open 打开制品下载流，通常由面板客户端提供
	Open func(ctx context.Context, job *api.Job) (io.ReadCloser, error)
}

// Reporter 接收任务执行过程中的阶段事件与日志
type Reporter interface {
	Event(stage, status, message string)
	Log(line string)
}

// Executor 部署执行器
type Executor struct {
	opt Options
	log *slog.Logger
}

// New 创建执行器
func New(opt Options, log *slog.Logger) *Executor {
	if log == nil {
		log = slog.Default()
	}
	return &Executor{opt: opt, log: log}
}

type runState struct {
	job    *api.Job
	appDir string
	part   string
	// anchor 切换前 current 指向的 release 目录（绝对路径），空表示首次部署
	anchor   string
	switched bool
	// secrets env_files 里的取值，写日志前脱敏
	secrets []string
	rep     Reporter
}

type step struct {
	stage string
	run   func(context.Context, *runState) (string, error)
}

// Run 执行一个部署任务并返回终态。每个阶段都通过 rep 上报 started 与 succeeded/failed 事件。
func (e *Executor) Run(ctx context.Context, job *api.Job, rep Reporter) api.CompleteRequest {
	res := api.CompleteRequest{Status: api.StatusFailed, StartedAt: time.Now().UnixMilli()}
	if e.opt.JobTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.opt.JobTimeout)
		defer cancel()
	}
	e.log.Debug("deploy job start", "job", job.ID, "type", job.Type, "app", job.App, "version", job.Version,
		"apps_root", e.opt.AppsRoot, "timeout", e.opt.JobTimeout)

	st := &runState{job: job, appDir: e.appDir(job.App), rep: rep}
	for _, s := range []step{
		{api.StagePrecheck, e.precheck},
		{api.StageDownload, e.download},
		{api.StageUnpack, e.unpack},
		{api.StageSwitch, e.switchVersion},
		{api.StageReload, e.reload},
		{api.StageHealthcheck, e.healthcheck},
		{api.StageCleanup, e.cleanup},
	} {
		rep.Event(s.stage, api.EventStarted, "")
		e.log.Debug("deploy stage start", "job", job.ID, "stage", s.stage)
		stepStart := time.Now()
		msg, err := s.run(ctx, st)
		if err != nil {
			msg = st.redact(err.Error())
			rep.Event(s.stage, api.EventFailed, msg)
			st.log("%s failed: %s", s.stage, msg)
			e.log.Debug("deploy stage failed", "job", job.ID, "stage", s.stage, "duration_ms", time.Since(stepStart).Milliseconds(), "err", msg)
			res.Error = s.stage + ": " + msg
			if st.switched {
				e.rollback(st, &res)
			}
			res.FinishedAt = time.Now().UnixMilli()
			return res
		}
		rep.Event(s.stage, api.EventSucceeded, msg)
		e.log.Debug("deploy stage succeeded", "job", job.ID, "stage", s.stage, "duration_ms", time.Since(stepStart).Milliseconds(), "message", msg)
	}
	res.Status = api.StatusSucceeded
	res.Summary = fmt.Sprintf("%s %s deployed, healthcheck passed", job.App, job.Version)
	res.FinishedAt = time.Now().UnixMilli()
	e.log.Debug("deploy job succeeded", "job", job.ID, "app", job.App, "version", job.Version,
		"duration_ms", res.FinishedAt-res.StartedAt)
	return res
}

// Stop 停掉应用（进程、服务或容器），供首次部署失败时清理与 demo 退出使用
func (e *Executor) Stop(ctx context.Context, job *api.Job) error {
	return e.reloader(job).Stop(ctx, e.appDir(job.App))
}

// RunUninstall 卸载应用：停掉服务并删除整个应用目录（releases、current、shared 一并删除）。
// 删除就是目的，没有回滚；应用目录本就不存在时按成功处理（幂等）。
func (e *Executor) RunUninstall(ctx context.Context, job *api.Job, rep Reporter) api.CompleteRequest {
	res := api.CompleteRequest{Status: api.StatusFailed, StartedAt: time.Now().UnixMilli()}
	if e.opt.JobTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.opt.JobTimeout)
		defer cancel()
	}

	prev, _ := e.CurrentVersion(job.App)
	appDir := e.appDir(job.App)
	for _, s := range []struct {
		stage string
		run   func(context.Context) (string, error)
	}{
		{api.StagePrecheck, func(context.Context) (string, error) {
			_, err := os.Stat(appDir)
			if os.IsNotExist(err) {
				return "app dir absent, nothing to uninstall", nil
			}
			if err != nil {
				return "", err
			}
			if prev == "" {
				return "app dir present, current not set", nil
			}
			return "app dir present, current → " + prev, nil
		}},
		{api.StageStop, func(ctx context.Context) (string, error) {
			if err := e.reloader(job).Stop(ctx, appDir); err != nil {
				return "", err
			}
			return "stopped", nil
		}},
		{api.StageRemove, func(context.Context) (string, error) {
			if err := os.RemoveAll(appDir); err != nil {
				return "", err
			}
			return "removed " + appDir, nil
		}},
	} {
		rep.Event(s.stage, api.EventStarted, "")
		msg, err := s.run(ctx)
		if err != nil {
			rep.Event(s.stage, api.EventFailed, err.Error())
			res.Error = s.stage + ": " + err.Error()
			res.FinishedAt = time.Now().UnixMilli()
			return res
		}
		rep.Event(s.stage, api.EventSucceeded, msg)
	}
	res.Status = api.StatusSucceeded
	if prev != "" {
		res.Summary = fmt.Sprintf("%s uninstalled (was %s)", job.App, prev)
	} else {
		res.Summary = fmt.Sprintf("%s uninstalled", job.App)
	}
	res.FinishedAt = time.Now().UnixMilli()
	return res
}

// CurrentVersion 返回应用 current 指向的版本目录名，尚未部署时为空
func (e *Executor) CurrentVersion(app string) (string, error) {
	target, err := readLink(filepath.Join(e.appDir(app), "current"))
	if err != nil {
		return "", err
	}
	if target == "" {
		return "", nil
	}
	return filepath.Base(target), nil
}

// rollback 把 current 拨回锚点版本并重启。回滚使用独立的上下文，不受原任务超时影响。
func (e *Executor) rollback(st *runState, res *api.CompleteRequest) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	st.rep.Event(api.StageRollback, api.EventStarted, "")
	e.log.Debug("deploy rollback start", "job", st.job.ID, "anchor", st.anchor, "failed_version", st.job.Version)
	rb := &api.RollbackInfo{}
	res.Rollback = rb
	if st.anchor == "" {
		// 首次部署没有可退回的版本，只把起不来的应用停掉
		if err := e.reloader(st.job).Stop(ctx, st.appDir); err != nil {
			st.log("stop after failed first deploy: %v", err)
		}
		st.rep.Event(api.StageRollback, api.EventFailed, "no previous version to roll back to")
		return
	}
	rb.Version = filepath.Base(st.anchor)

	cur := filepath.Join(st.appDir, "current")
	if err := replaceLink(cur, filepath.Join("releases", rb.Version), st.anchor); err != nil {
		res.Error += fmt.Sprintf("; rollback to %s failed: %v", rb.Version, err)
		st.rep.Event(api.StageRollback, api.EventFailed, st.redact(err.Error()))
		return
	}
	rb.Performed = true
	if _, err := e.reloader(st.job).Reload(ctx, st.appDir); err != nil {
		res.Error += fmt.Sprintf("; rolled back to %s but restart failed: %v", rb.Version, err)
		st.rep.Event(api.StageRollback, api.EventFailed, st.redact(err.Error()))
		return
	}
	if err := e.waitHealthy(ctx, st); err != nil {
		res.Error += fmt.Sprintf("; rolled back to %s but healthcheck failed: %v", rb.Version, err)
		st.rep.Event(api.StageRollback, api.EventFailed, "rolled back to "+rb.Version+", still unhealthy")
		return
	}
	rb.Healthy = true
	st.log("rolled back to %s, healthy", rb.Version)
	st.rep.Event(api.StageRollback, api.EventSucceeded, "rolled back to "+rb.Version+", healthy")
}

func (e *Executor) appDir(app string) string {
	return filepath.Join(e.opt.AppsRoot, app)
}

func (e *Executor) precheck(ctx context.Context, st *runState) (string, error) {
	for _, d := range []string{e.opt.AppsRoot, st.appDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return "", err
		}
	}
	usage, err := disk.Usage(e.opt.AppsRoot)
	if err != nil {
		return "", err
	}
	freeMB := int64(usage.Free) >> 20
	if min := int64(st.job.Recipe.Precheck.MinFreeDiskMB); freeMB < min {
		return "", fmt.Errorf("free disk %d MB is below the required %d MB", freeMB, min)
	}
	for _, f := range st.job.Recipe.EnvFiles {
		if err := checkSecretFile(e.opt.SecretsDir, f); err != nil {
			return "", err
		}
	}
	msg := fmt.Sprintf("free disk %d MB", freeMB)
	if usesProcess(st.job.Recipe) {
		switch rt := st.job.Recipe.Host.EffectiveRuntime(); rt {
		case api.RuntimeJava:
			java, err := exec.LookPath(e.opt.JavaBin)
			if err != nil {
				return "", fmt.Errorf("java (%s) not found: %w", e.opt.JavaBin, err)
			}
			msg += ", java " + java
			e.log.Debug("deploy precheck ok", "job", st.job.ID, "free_disk_mb", freeMB, "runtime", rt, "java", java,
				"min_free_disk_mb", st.job.Recipe.Precheck.MinFreeDiskMB, "env_files", len(st.job.Recipe.EnvFiles))
		case api.RuntimeNode:
			node, err := exec.LookPath("node")
			if err != nil {
				return "", fmt.Errorf("node not found: %w", err)
			}
			msg += ", node " + node
			e.log.Debug("deploy precheck ok", "job", st.job.ID, "free_disk_mb", freeMB, "runtime", rt, "node", node,
				"min_free_disk_mb", st.job.Recipe.Precheck.MinFreeDiskMB, "env_files", len(st.job.Recipe.EnvFiles))
		case api.RuntimeGo:
			msg += ", go binary " + st.job.Recipe.Host.Entry
			e.log.Debug("deploy precheck ok", "job", st.job.ID, "free_disk_mb", freeMB, "runtime", rt,
				"entry", st.job.Recipe.Host.Entry, "min_free_disk_mb", st.job.Recipe.Precheck.MinFreeDiskMB,
				"env_files", len(st.job.Recipe.EnvFiles))
		}
	} else {
		e.log.Debug("deploy precheck ok", "job", st.job.ID, "free_disk_mb", freeMB,
			"min_free_disk_mb", st.job.Recipe.Precheck.MinFreeDiskMB, "env_files", len(st.job.Recipe.EnvFiles))
	}
	return msg, nil
}

func (e *Executor) download(ctx context.Context, st *runState) (string, error) {
	if e.opt.Open == nil {
		return "", errors.New("no artifact source configured")
	}
	rc, err := e.opt.Open(ctx, st.job)
	if err != nil {
		return "", err
	}
	defer rc.Close()

	st.part = filepath.Join(st.appDir, "incoming", st.job.ID+".part")
	if err := os.MkdirAll(filepath.Dir(st.part), 0o755); err != nil {
		return "", err
	}
	f, err := os.OpenFile(st.part, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, h), rc)
	closeErr := f.Close()
	if copyErr != nil {
		os.Remove(st.part)
		return "", copyErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != st.job.Artifact.SHA256 {
		os.Remove(st.part)
		return "", fmt.Errorf("sha256 mismatch: panel says %s, downloaded %s", st.job.Artifact.SHA256, got)
	}
	if size := st.job.Artifact.Size; size > 0 && n != size {
		os.Remove(st.part)
		return "", fmt.Errorf("size mismatch: panel says %d bytes, downloaded %d", size, n)
	}
	e.log.Debug("deploy download ok", "job", st.job.ID, "artifact", st.job.Artifact.ID, "bytes", n,
		"sha256", st.job.Artifact.SHA256, "part", st.part)
	return fmt.Sprintf("%s → %s (%d bytes)", st.job.Artifact.ID, st.part, n), nil
}

func (e *Executor) unpack(ctx context.Context, st *runState) (string, error) {
	releases := filepath.Join(st.appDir, "releases")
	if err := os.MkdirAll(releases, 0o755); err != nil {
		return "", err
	}
	staging := filepath.Join(releases, ".staging-"+st.job.Version+"."+st.job.ID)
	if err := os.RemoveAll(staging); err != nil {
		return "", err
	}
	ready := false
	defer func() {
		if !ready {
			// 没成功就把临时目录与下载的制品一起清掉，失败重试不会堆积
			os.RemoveAll(staging)
			os.Remove(st.part)
		}
	}()
	if err := extract(st.part, staging, st.job.Artifact.SHA256); err != nil {
		return "", err
	}
	r := st.job.Recipe
	switch {
	case usesProcess(r):
		required := r.Host.Entry
		if r.Host.EffectiveRuntime() == api.RuntimeJava {
			required = r.Host.Jar
		}
		if _, err := os.Stat(filepath.Join(staging, required)); err != nil {
			return "", fmt.Errorf("artifact has no %s", required)
		}
	case r.Executor == api.ExecutorDocker:
		if _, err := os.Stat(filepath.Join(staging, r.Docker.ComposeFile)); err != nil {
			return "", fmt.Errorf("artifact has no %s", r.Docker.ComposeFile)
		}
	}

	final := filepath.Join(releases, st.job.Version)
	same, err := sameArtifact(final, st.job.Artifact.SHA256)
	if err != nil {
		return "", err
	}
	if same {
		// 同一份制品已经在位（重跑同一个任务）：不替换可能正在使用的目录
		os.RemoveAll(staging)
	} else {
		if err := os.RemoveAll(final); err != nil {
			return "", fmt.Errorf("release %s cannot be replaced, it may be in use: %w", st.job.Version, err)
		}
		if err := os.Rename(staging, final); err != nil {
			return "", err
		}
	}
	os.Remove(st.part)
	ready = true
	e.log.Debug("deploy unpack ok", "job", st.job.ID, "version", st.job.Version, "release_dir", final,
		"artifact", st.job.Artifact.ID)
	return fmt.Sprintf("sha256 ok, release %s ready", st.job.Version), nil
}

func (e *Executor) switchVersion(ctx context.Context, st *runState) (string, error) {
	cur := filepath.Join(st.appDir, "current")
	target := filepath.Join(st.appDir, "releases", st.job.Version)
	if _, err := os.Stat(target); err != nil {
		return "", fmt.Errorf("release %s missing: %w", st.job.Version, err)
	}
	anchor, err := readLink(cur)
	if err != nil {
		return "", err
	}
	st.anchor = anchor
	if err := replaceLink(cur, filepath.Join("releases", st.job.Version), target); err != nil {
		return "", err
	}
	st.switched = true
	e.log.Debug("deploy switch ok", "job", st.job.ID, "app", st.job.App, "from", anchor,
		"to", target, "first_deploy", anchor == "")
	if anchor == "" {
		return "current → " + st.job.Version + " (first deploy)", nil
	}
	return "current → " + st.job.Version + " (was " + filepath.Base(anchor) + ")", nil
}

func (e *Executor) reload(ctx context.Context, st *runState) (string, error) {
	r := e.reloader(st.job)
	msg, err := r.Reload(ctx, st.appDir)
	if p, ok := r.(*processReloader); ok {
		st.secrets = p.secrets
	}
	return msg, err
}

func (e *Executor) healthcheck(ctx context.Context, st *runState) (string, error) {
	started := time.Now()
	if err := e.waitHealthy(ctx, st); err != nil {
		return "", err
	}
	return "healthy after " + time.Since(started).Round(time.Millisecond).String(), nil
}

func (e *Executor) waitHealthy(ctx context.Context, st *runState) error {
	hc := st.job.Recipe.Healthcheck
	var last error
	for attempt := 1; attempt <= hc.Retries; attempt++ {
		err := probe(ctx, st.job.Recipe)
		if err == nil {
			return nil
		}
		last = err
		st.log("healthcheck %d/%d: %v", attempt, hc.Retries, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(hc.IntervalSec) * time.Second):
		}
	}
	return fmt.Errorf("not healthy after %d attempts: %v", hc.Retries, last)
}

func (e *Executor) cleanup(ctx context.Context, st *runState) (string, error) {
	releases := filepath.Join(st.appDir, "releases")
	entries, err := os.ReadDir(releases)
	if err != nil {
		return "", err
	}
	current := st.job.Version
	if st.anchor != "" {
		current = filepath.Base(st.anchor)
	}
	var dirs []os.DirEntry
	for _, en := range entries {
		if strings.HasPrefix(en.Name(), ".staging-") {
			if err := os.RemoveAll(filepath.Join(releases, en.Name())); err != nil {
				return "", err
			}
			continue
		}
		if en.IsDir() {
			dirs = append(dirs, en)
		}
	}
	sort.Slice(dirs, func(i, j int) bool {
		ti, _ := dirs[i].Info()
		tj, _ := dirs[j].Info()
		return ti.ModTime().After(tj.ModTime())
	})
	keep := st.job.Recipe.RetainReleases
	kept, removed := 0, 0
	for i, d := range dirs {
		// 回滚锚点与本次部署的版本永远保留，其余按修改时间只留最近 keep 个
		if i < keep || d.Name() == current || d.Name() == st.job.Version {
			kept++
			continue
		}
		if err := os.RemoveAll(filepath.Join(releases, d.Name())); err != nil {
			return "", err
		}
		removed++
	}
	incoming := filepath.Join(st.appDir, "incoming")
	if stale, _ := os.ReadDir(incoming); len(stale) > 0 {
		for _, f := range stale {
			os.Remove(filepath.Join(incoming, f.Name()))
		}
	}
	e.log.Debug("deploy cleanup", "job", st.job.ID, "releases_kept", kept, "releases_removed", removed,
		"retain_releases", keep)
	return fmt.Sprintf("%d releases kept, %d removed", kept, removed), nil
}

var probeClient = &http.Client{Timeout: 2 * time.Second}

func probe(ctx context.Context, r api.Recipe) error {
	hc := r.Healthcheck
	switch hc.Type {
	case api.HealthHTTP:
		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			fmt.Sprintf("http://127.0.0.1:%d%s", hc.Port, hc.Path), nil)
		if err != nil {
			return err
		}
		resp, err := probeClient.Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode >= 400 {
			return fmt.Errorf("http %d", resp.StatusCode)
		}
		return nil
	case api.HealthTCP:
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", hc.Port), 2*time.Second)
		if err != nil {
			return err
		}
		return conn.Close()
	case api.HealthSystemd:
		return exec.CommandContext(ctx, "systemctl", "is-active", "--quiet", r.Host.Unit).Run()
	}
	return fmt.Errorf("unknown healthcheck type %q", hc.Type)
}

func (e *Executor) reloader(job *api.Job) reloader {
	r := job.Recipe
	switch {
	case usesProcess(r):
		return newProcessReloader(job, e.opt, e.log)
	case r.Executor == api.ExecutorHost:
		return &systemdReloader{unit: r.Host.Unit, log: e.log}
	default:
		return &dockerReloader{app: job.App, composeFile: r.Docker.ComposeFile, env: envList(r.Env), log: e.log}
	}
}

func (st *runState) log(format string, args ...any) {
	st.rep.Log(st.redact(fmt.Sprintf(format, args...)))
}

func (st *runState) redact(s string) string {
	for _, v := range st.secrets {
		if len(v) >= 4 {
			s = strings.ReplaceAll(s, v, "***")
		}
	}
	return s
}

func usesProcess(r api.Recipe) bool {
	return r.Executor == api.ExecutorHost && r.Host.Strategy == api.StrategyProcess
}

func extract(archive, dir, sha string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	if err := artifact.Unpack(gz, dir); err != nil {
		return fmt.Errorf("unpack %s: %w", filepath.Base(archive), err)
	}
	return os.WriteFile(filepath.Join(dir, artifact.Marker), []byte(sha+"\n"), 0o644)
}

func sameArtifact(dir, sha string) (bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, artifact.Marker))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(data)) == sha, nil
}

func checkSecretFile(secretsDir, file string) error {
	if _, err := os.Stat(file); err != nil {
		return fmt.Errorf("env file %s: %w", file, err)
	}
	if secretsDir == "" {
		return nil
	}
	root, err := filepath.Abs(secretsDir)
	if err != nil {
		return err
	}
	target, err := filepath.Abs(file)
	if err != nil {
		return err
	}
	if target != root && !strings.HasPrefix(target, root+string(filepath.Separator)) {
		return fmt.Errorf("env file %s is outside the secrets dir %s", file, secretsDir)
	}
	return nil
}
