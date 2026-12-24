// Package poller 是部署 Agent 的运行主体：注册、心跳、长轮询领任务、续租，并把任务交给 executor。
//
// Agent 自身不监听任何端口，所有通信都是主动出站。
package poller

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/geelato/deploy-agent/internal/deploy/api"
	agentaudit "github.com/geelato/deploy-agent/internal/deploy/audit"
	"github.com/geelato/deploy-agent/internal/deploy/config"
	"github.com/geelato/deploy-agent/internal/deploy/executor"
	"github.com/geelato/deploy-agent/internal/deploy/jobstore"
	"github.com/geelato/deploy-agent/internal/deploy/metrics"
	opssvc "github.com/geelato/deploy-agent/internal/deploy/ops"
	"github.com/geelato/deploy-agent/internal/deploy/ops/safety"
	"github.com/geelato/deploy-agent/internal/deploy/panelclient"
	"github.com/geelato/deploy-agent/internal/deploy/signer"
	"github.com/geelato/deploy-agent/internal/deploy/store"
	"github.com/geelato/deploy-agent/internal/version"
	"github.com/geelato/deploy-agent/pkg/audit"
	"github.com/geelato/deploy-agent/pkg/platform"
)

const (
	tokenFile    = "token"
	identityFile = "identity.json"
	deployDB     = "deploy.db"
	auditDB      = "audit.db"

	phaseDeploy audit.Phase = "deploy"
	phaseOps    audit.Phase = "ops"
)

type identity struct {
	AgentID        string `json:"agent_id"`
	PanelURL       string `json:"panel_url"`
	PanelPublicKey string `json:"panel_public_key"`
}

// Options 可替换的行为，主要供测试使用
type Options struct {
	// Execute 替换真实执行器
	Execute func(ctx context.Context, job *api.Job, rep executor.Reporter) api.CompleteRequest
	// Open 替换制品下载来源
	Open func(ctx context.Context, job *api.Job) (io.ReadCloser, error)
	// OpsLLM 替换运维 LLM 决策器（测试用）
	OpsLLM safety.LLMCaller
}

// Agent 部署/运维 Agent 运行实例
type Agent struct {
	cfg     *config.Config
	opt     Options
	log     *slog.Logger
	store   *store.Store
	audit   *agentaudit.Logger
	client  *panelclient.Client
	agentID string
	pub     ed25519.PublicKey
	ops     *opssvc.Service

	runningMu sync.Mutex
	running   map[string]*api.Job

	deploySem chan struct{}
	opsSem    chan struct{}
	wg        sync.WaitGroup
}

// New 打开本地任务库与审计库。之前进程中断时留在 running 的记录会被标记为 interrupted，等面板重新派发时重跑。
func New(cfg *config.Config, opt Options, log *slog.Logger) (*Agent, error) {
	if log == nil {
		log = slog.Default()
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.Paths.DataDir, 0o700); err != nil {
		return nil, err
	}
	st, err := store.Open(cfg.DataPath(deployDB), log)
	if err != nil {
		return nil, err
	}
	n, err := st.RecoverInterrupted()
	if err != nil {
		st.Close()
		return nil, err
	}
	if n > 0 {
		log.Warn("found jobs interrupted by a previous exit, they will run again when the panel re-dispatches them", "count", n)
	}
	al, err := agentaudit.NewLogger(cfg.DataPath(auditDB), log)
	if err != nil {
		st.Close()
		return nil, err
	}
	opsConc := cfg.Ops.MaxConcurrent
	if opsConc <= 0 {
		opsConc = 1
	}
	return &Agent{
		cfg:       cfg,
		opt:       opt,
		log:       log,
		store:     st,
		audit:     al,
		running:   map[string]*api.Job{},
		deploySem: make(chan struct{}, 1),
		opsSem:    make(chan struct{}, opsConc),
	}, nil
}

// Close 关闭本地资源。必须在 Run 返回之后调用。
func (a *Agent) Close() error {
	if err := a.audit.Close(); err != nil {
		a.log.Warn("close audit log failed", "err", err)
	}
	return a.store.Close()
}

// Run 注册（仅首次）、启动心跳，然后循环领任务并执行，直到 ctx 结束。
func (a *Agent) Run(ctx context.Context) error {
	client, agentID, pub, err := a.ensureIdentity(ctx)
	if err != nil {
		return err
	}
	a.client, a.agentID, a.pub = client, agentID, pub
	if a.cfg.HasRole(config.RoleOps) {
		svc, err := opssvc.NewService(a.cfg.Ops, a.audit, opssvc.Options{
			LLM:        a.opt.OpsLLM,
			Approver:   opssvc.NewPanelApprover(client, secs(a.cfg.Ops.PollIntervalSec), secs(a.cfg.Ops.ApprovalTimeoutSec), a.log),
			JobTimeout: secs(a.cfg.Runtime.JobTimeoutSec),
		}, a.log)
		if err != nil {
			return err
		}
		a.ops = svc
	}
	a.log.Info("agent online", "agent", agentID, "panel", a.cfg.Panel.URL, "roles", a.cfg.Agent.Roles)

	hbCtx, cancelHB := context.WithCancel(ctx)
	defer a.wg.Wait()
	defer cancelHB()
	go a.heartbeatLoop(hbCtx)

	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return nil
		}
		job, raw, err := a.client.ClaimWithRaw(ctx, secs(a.cfg.Runtime.ClaimHoldSec))
		if err != nil {
			if errors.Is(err, panelclient.ErrUnauthorized) {
				return fmt.Errorf("面板拒绝了 Agent 令牌，需要重新注册: %w", err)
			}
			if ctx.Err() != nil {
				return nil
			}
			a.log.Warn("claim failed", "err", err, "retry_in", backoff)
			if !sleepContext(ctx, backoff) {
				return nil
			}
			backoff = min(backoff*2, time.Minute)
			continue
		}
		backoff = time.Second
		if job == nil {
			continue
		}
		a.wg.Add(1)
		go func(job *api.Job, raw []byte) {
			defer a.wg.Done()
			a.handleJob(ctx, job, raw)
		}(job, raw)
	}
}

// StopApp 停掉应用，供 demo 退出时使用
func (a *Agent) StopApp(ctx context.Context, app string, recipe api.Recipe) error {
	return executor.New(a.executorOptions(), a.log).Stop(ctx, &api.Job{App: app, Recipe: recipe})
}

// CurrentVersion 返回应用 current 指向的版本目录名，尚未部署时为空
func (a *Agent) CurrentVersion(app string) (string, error) {
	return executor.New(a.executorOptions(), a.log).CurrentVersion(app)
}

// ensureIdentity 已有身份就直接用；否则用一次性令牌注册，并把永久令牌与面板公钥落盘，之后重启不再注册。
func (a *Agent) ensureIdentity(ctx context.Context) (*panelclient.Client, string, ed25519.PublicKey, error) {
	var id identity
	data, err := os.ReadFile(a.cfg.DataPath(identityFile))
	if err == nil && json.Unmarshal(data, &id) == nil && id.PanelURL == a.cfg.Panel.URL {
		if token, err := os.ReadFile(a.cfg.DataPath(tokenFile)); err == nil && len(token) > 0 {
			if pub, err := hex.DecodeString(id.PanelPublicKey); err == nil && len(pub) == ed25519.PublicKeySize {
				client, err := panelclient.New(a.cfg.Panel.URL, string(token), a.log)
				if err != nil {
					return nil, "", nil, err
				}
				a.log.Info("using stored identity", "agent", id.AgentID)
				return client, id.AgentID, ed25519.PublicKey(pub), nil
			}
		}
	}

	if a.cfg.Panel.EnrollmentToken == "" {
		return nil, "", nil, fmt.Errorf("no stored identity for %s and panel.enrollment_token is empty", a.cfg.Panel.URL)
	}
	anon, err := panelclient.New(a.cfg.Panel.URL, "", a.log)
	if err != nil {
		return nil, "", nil, err
	}
	hostname, _ := os.Hostname()
	info := platform.Current()
	resp, err := anon.Register(ctx, &api.RegisterRequest{
		EnrollmentToken: a.cfg.Panel.EnrollmentToken,
		Hostname:        hostname,
		Os:              info.OS,
		Arch:            info.Arch,
		AgentVersion:    version.Version,
		Roles:           a.cfg.Agent.Roles,
		Tags:            a.cfg.Runtime.Tags,
	})
	if err != nil {
		return nil, "", nil, fmt.Errorf("register with panel: %w", err)
	}
	pub, err := hex.DecodeString(resp.PanelPublicKey)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return nil, "", nil, fmt.Errorf("panel returned an invalid public key")
	}
	id = identity{AgentID: resp.AgentID, PanelURL: a.cfg.Panel.URL, PanelPublicKey: resp.PanelPublicKey}
	idData, _ := json.MarshalIndent(id, "", "  ")
	if err := os.WriteFile(a.cfg.DataPath(tokenFile), []byte(resp.Token), 0o600); err != nil {
		return nil, "", nil, err
	}
	if err := os.WriteFile(a.cfg.DataPath(identityFile), idData, 0o600); err != nil {
		return nil, "", nil, err
	}
	a.log.Info("registered with panel", "agent", resp.AgentID, "hostname", hostname)
	return anon.WithToken(resp.Token), resp.AgentID, ed25519.PublicKey(pub), nil
}

func logAgent(jd *jobstore.Dir, log *slog.Logger, format string, args ...any) {
	if err := jd.Agentf(format, args...); err != nil {
		log.Warn("write agent job log failed", "dir", jd.Path(), "err", err)
	}
}

func (a *Agent) handleJob(ctx context.Context, job *api.Job, rawTask []byte) {
	a.addRunning(job)
	defer a.clearRunning(job.ID)

	var jd *jobstore.Dir
	if dir, err := jobstore.Create(a.cfg.DataPath("jobs"), job.ID); err != nil {
		a.log.Warn("create job directory failed", "job", job.ID, "err", err)
	} else {
		jd = dir
		defer jd.Close()
		if len(rawTask) == 0 {
			rawTask, _ = json.Marshal(job)
		}
		if err := jd.WriteJob(rawTask); err != nil {
			a.log.Warn("write job.json failed", "job", job.ID, "dir", jd.Path(), "err", err)
		}
	}
	a.log.Info("job claimed", "job", job.ID, "type", job.Type, "app", job.App, "version", job.Version, "attempt", job.Attempt,
		"job_dir", jd.Path())
	logAgent(jd, a.log, "INFO job claimed job=%s type=%s app=%s version=%s attempt=%d",
		job.ID, job.Type, job.App, job.Version, job.Attempt)

	report := func(res api.CompleteRequest) {
		if err := jd.WriteResult(&res); err != nil {
			a.log.Warn("write result.json failed", "job", job.ID, "dir", jd.Path(), "err", err)
			logAgent(jd, a.log, "WARN write result.json failed: %v", err)
		}
		a.store.Finish(job.ID, &res)
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if err := a.client.Complete(ctx, job.ID, &res); err != nil {
			a.log.Error("report result to panel failed", "job", job.ID, "err", err)
			logAgent(jd, a.log, "ERROR report result to panel failed: %v", err)
		} else {
			logAgent(jd, a.log, "INFO report result to panel ok status=%s error=%q", res.Status, res.Error)
		}
	}

	if err := signer.Verify(a.pub, job); err != nil {
		// 验签不过一律不执行，只把拒绝的结果回报给面板
		a.log.Error("job rejected: signature check failed", "job", job.ID, "err", err)
		logAgent(jd, a.log, "ERROR job rejected: signature check failed: %v", err)
		now := time.Now().UnixMilli()
		if _, _, serr := a.store.BeginJob(job.ID, job.Type, job.App, job.Version); serr != nil {
			a.log.Error("record rejected job failed", "job", job.ID, "err", serr)
			logAgent(jd, a.log, "ERROR record rejected job failed: %v", serr)
		}
		report(api.CompleteRequest{Status: api.StatusFailed, Error: "rejected: " + err.Error(), StartedAt: now, FinishedAt: now})
		return
	}

	replay, isReplay, err := a.store.BeginJob(job.ID, job.Type, job.App, job.Version)
	if err != nil {
		a.log.Error("record job failed", "job", job.ID, "err", err)
		logAgent(jd, a.log, "ERROR record job failed: %v", err)
		return
	}
	if isReplay {
		a.log.Info("job already finished locally, replaying the stored result", "job", job.ID, "status", replay.Status)
		logAgent(jd, a.log, "INFO job already finished locally, replaying stored result status=%s", replay.Status)
		if err := jd.Task(fmt.Sprintf("stored result replayed status=%s summary=%s error=%s", replay.Status, replay.Summary, replay.Error)); err != nil {
			a.log.Warn("write task.log failed", "job", job.ID, "err", err)
		}
		report(*replay)
		return
	}
	if !a.roleAllows(job.Type) {
		msg := fmt.Sprintf("job type %q is not allowed for agent roles %v", job.Type, a.cfg.Agent.Roles)
		a.log.Error("job rejected: role mismatch", "job", job.ID, "type", job.Type, "roles", a.cfg.Agent.Roles)
		logAgent(jd, a.log, "ERROR job rejected: role mismatch: %s", msg)
		now := time.Now().UnixMilli()
		report(api.CompleteRequest{Status: api.StatusFailed, Error: "rejected: " + msg, StartedAt: now, FinishedAt: now})
		return
	}

	leaseCtx, stopLease := context.WithCancel(ctx)
	defer stopLease()
	go a.leaseLoop(leaseCtx, job.ID, jd)

	sem := a.semFor(job.Type)
	logAgent(jd, a.log, "INFO waiting for execution slot type=%s", job.Type)
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-ctx.Done():
		logAgent(jd, a.log, "WARN job cancelled while waiting for execution slot: %v", ctx.Err())
		return
	}
	logAgent(jd, a.log, "INFO job execution started type=%s", job.Type)

	phase := phaseDeploy
	if job.Type == api.TypeOps {
		phase = phaseOps
	}
	rep := &reporter{agent: a, jobID: job.ID, phase: phase, jobDir: jd}
	res := a.execute(ctx, job, rep)
	logAgent(jd, a.log, "INFO job execution finished status=%s error=%q", res.Status, res.Error)
	report(res)
	a.log.Info("job finished", "job", job.ID, "type", job.Type, "status", res.Status, "err", res.Error, "job_dir", jd.Path())
}

func (a *Agent) addRunning(job *api.Job) {
	a.runningMu.Lock()
	defer a.runningMu.Unlock()
	a.running[job.ID] = job
}

func (a *Agent) clearRunning(jobID string) {
	a.runningMu.Lock()
	defer a.runningMu.Unlock()
	delete(a.running, jobID)
}

func (a *Agent) runningIDs() []string {
	a.runningMu.Lock()
	defer a.runningMu.Unlock()
	ids := make([]string, 0, len(a.running))
	for id := range a.running {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (a *Agent) roleAllows(jobType string) bool {
	// 卸载属于部署职责的一部分，不单设角色
	if jobType == api.TypeUninstall {
		jobType = api.TypeDeploy
	}
	for _, r := range a.cfg.Agent.Roles {
		if r == jobType {
			return true
		}
	}
	return false
}

func (a *Agent) semFor(jobType string) chan struct{} {
	if jobType == api.TypeOps {
		return a.opsSem
	}
	return a.deploySem
}

func (a *Agent) execute(ctx context.Context, job *api.Job, rep executor.Reporter) api.CompleteRequest {
	if a.opt.Execute != nil {
		return a.opt.Execute(ctx, job, rep)
	}
	if job.Type == api.TypeOps {
		if a.ops == nil {
			return api.CompleteRequest{Status: api.StatusFailed, Error: "ops role is not enabled on this agent", StartedAt: time.Now().UnixMilli(), FinishedAt: time.Now().UnixMilli()}
		}
		return a.ops.Run(ctx, job, rep)
	}
	if job.Type == api.TypeUninstall {
		return executor.New(a.executorOptions(), a.log).RunUninstall(ctx, job, rep)
	}
	return executor.New(a.executorOptions(), a.log).Run(ctx, job, rep)
}

func (a *Agent) executorOptions() executor.Options {
	open := a.opt.Open
	if open == nil {
		open = func(ctx context.Context, job *api.Job) (io.ReadCloser, error) {
			return a.client.Download(ctx, job)
		}
	}
	// 应用进程以应用目录为 cwd 启动，路径一律绝对化，相对的 apps_root 才不会传给 java
	appsRoot := a.cfg.Paths.AppsRoot
	if abs, err := filepath.Abs(appsRoot); err == nil {
		appsRoot = abs
	}
	return executor.Options{
		AppsRoot:   appsRoot,
		SecretsDir: a.cfg.Paths.SecretsDir,
		JavaBin:    a.cfg.Runtime.JavaBin,
		JobTimeout: secs(a.cfg.Runtime.JobTimeoutSec),
		Open:       open,
	}
}

func (a *Agent) heartbeatLoop(ctx context.Context) {
	interval := secs(a.cfg.Runtime.HeartbeatIntervalSec)
	for {
		req := &api.HeartbeatRequest{Ts: time.Now().Unix(), Metrics: metrics.Collect(), Roles: a.cfg.Agent.Roles}
		ids := a.runningIDs()
		req.RunningJobIDs = ids
		if len(ids) > 0 {
			req.RunningJobID = ids[0]
		}
		a.log.Debug("heartbeat", "agent", a.agentID, "running_job_ids", ids, "roles", a.cfg.Agent.Roles)
		resp, err := a.client.Heartbeat(ctx, req)
		switch {
		case err == nil:
			if n := secs(resp.HeartbeatIntervalSec); n > 0 && n != interval {
				interval = n
			}
		case ctx.Err() != nil:
			return
		default:
			a.log.Warn("heartbeat failed", "err", err)
		}
		if !sleepContext(ctx, interval) {
			return
		}
	}
}

func (a *Agent) leaseLoop(ctx context.Context, jobID string, jd *jobstore.Dir) {
	ticker := time.NewTicker(secs(a.cfg.Runtime.LeaseRenewSec))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := a.client.RenewLease(ctx, jobID); err != nil {
				if ctx.Err() == nil {
					a.log.Warn("lease renew failed", "job", jobID, "err", err)
					logAgent(jd, a.log, "WARN lease renew failed: %v", err)
				}
			} else {
				a.log.Debug("lease renewed", "job", jobID)
				logAgent(jd, a.log, "DEBUG lease renewed")
			}
		}
	}
}

// reporter 上报执行过程：面板（事件与日志）、本地任务库；阶段事件同时写入本地审计库，并写入任务目录 task.log
type reporter struct {
	agent  *Agent
	jobID  string
	phase  audit.Phase
	jobDir *jobstore.Dir
}

func (r *reporter) taskLog(line string) {
	if err := r.jobDir.Task(line); err != nil {
		r.agent.log.Warn("write task.log failed", "job", r.jobID, "dir", r.jobDir.Path(), "err", err)
	}
}

func (r *reporter) Event(stage, status, message string) {
	now := time.Now()
	ev := api.Event{Stage: stage, Status: status, At: now.UnixMilli(), Message: message}
	r.agent.log.Info("stage", "job", r.jobID, "stage", stage, "status", status, "message", message)
	r.taskLog(fmt.Sprintf("stage=%s status=%s message=%s", stage, status, message))
	r.agent.store.AppendLogs(r.jobID, []string{fmt.Sprintf("%s %s %s", stage, status, message)})
	r.send(func(ctx context.Context) error { return r.agent.client.Event(ctx, r.jobID, ev) })
	r.agent.audit.Log(&audit.Entry{
		Timestamp: now,
		TaskID:    r.jobID,
		AgentID:   r.agent.agentID,
		Phase:     r.phase,
		Actor:     audit.ActorAgent,
		Action:    stage + ":" + status,
		Output:    []byte(message),
	})
}

func (r *reporter) Log(line string) {
	r.taskLog(line)
	r.agent.store.AppendLogs(r.jobID, []string{line})
	r.send(func(ctx context.Context) error { return r.agent.client.Logs(ctx, r.jobID, []string{line}) })
}

// send 上报不能跟着任务上下文一起取消：任务超时或 Agent 退出时，最后的事件仍然要送达
func (r *reporter) send(call func(context.Context) error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := call(ctx); err != nil {
		r.agent.log.Warn("report to panel failed", "job", r.jobID, "err", err)
	}
}

func secs(n int) time.Duration {
	return time.Duration(n) * time.Second
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
