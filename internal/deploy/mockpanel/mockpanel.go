// Package mockpanel 是控制面板的进程内模拟实现。
//
// 面板本体（panel/）还没有功能，mock 让部署 Agent 能在本机跑通完整闭环。
// 它按 api 包的契约实现全部 Agent 端点，并用一组面板侧接口暴露任务结果，可以当作开发面板时的协议参照。
package mockpanel

import (
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/geelato/deploy-agent/internal/deploy/api"
	"github.com/geelato/deploy-agent/internal/deploy/artifact"
	"github.com/geelato/deploy-agent/internal/deploy/config"
	"github.com/geelato/deploy-agent/internal/deploy/signer"
)

// 面板侧的任务状态
const (
	StatusPending = "pending"
	StatusClaimed = "claimed"
	StatusRunning = "running"
)

const (
	maxAttempts = 3
	logCap      = 2000
)

// Options mock 面板配置
type Options struct {
	// Addr 监听地址，端口为 0 时由系统分配
	Addr string
	// ArtifactDir 制品目录：<app>@<version>.tar.gz，可选的 <app>.recipe.json 覆盖该应用的默认 recipe
	ArtifactDir string
	// KeyDir 持久化签名私钥的目录，为空时每次启动生成新密钥
	KeyDir string
	// EnrollmentToken 预置的一次性注册令牌
	EnrollmentToken string
	LeaseTTL        time.Duration
	JobTTL          time.Duration
	HeartbeatSec    int
	// AutoApprove 自动通过所有运维审批（仅 demo/测试用）
	AutoApprove bool
}

type artifactEntry struct {
	ID      string
	App     string
	Version string
	SHA256  string
	Size    int64
	Path    string
	Recipe  api.Recipe
}

type node struct {
	ID            string
	Hostname      string
	Os            string
	Arch          string
	AgentVersion  string
	Roles         []string
	Tags          []string
	Token         string
	LastHeartbeat time.Time
	Metrics       *api.Metrics
}

type job struct {
	ID         string
	Type       string
	App        string
	Version    string
	Recipe     api.Recipe
	Ops        *api.OpsTask
	Status     string
	Attempt    int
	AgentID    string
	CreatedAt  time.Time
	StartedAt  time.Time
	FinishedAt time.Time
	LeaseUntil time.Time
	Result     *api.CompleteRequest
	Events     []api.Event
	Logs       []string
}

type approvalRecord struct {
	ID        string
	JobID     string
	AgentID   string
	Req       api.ApprovalRequest
	Status    string
	Approver  string
	Reason    string
	CreatedAt time.Time
	DecidedAt time.Time
}

// ApprovalView 面板侧看到的审批记录
type ApprovalView struct {
	ID            string         `json:"approval_id"`
	JobID         string         `json:"job_id"`
	AgentID       string         `json:"agent_id"`
	PlanHash      string         `json:"plan_hash"`
	Tool          string         `json:"tool"`
	Params        map[string]any `json:"params,omitempty"`
	RiskLevel     string         `json:"risk_level"`
	ActionSummary string         `json:"action_summary,omitempty"`
	DryrunResult  string         `json:"dryrun_result,omitempty"`
	AffectedPaths []string       `json:"affected_paths,omitempty"`
	Status        string         `json:"status"`
	Approver      string         `json:"approver,omitempty"`
	Reason        string         `json:"reason,omitempty"`
	CreatedAt     time.Time      `json:"created_at"`
	DecidedAt     *time.Time     `json:"decided_at,omitempty"`
}

// Panel mock 面板
type Panel struct {
	opt  Options
	log  *slog.Logger
	priv ed25519.PrivateKey
	pub  ed25519.PublicKey

	mu            sync.Mutex
	enroll        map[string]bool
	nodes         map[string]*node
	tokens        map[string]string
	jobs          map[string]*job
	order         []string
	artifacts     map[string]*artifactEntry
	approvals     map[string]*approvalRecord
	approvalOrder []string
	nextJob       int
	nextApproval  int
	notify        chan struct{}

	listener net.Listener
	server   *http.Server
	stop     context.CancelFunc
}

// New 创建 mock 面板：加载签名私钥与制品，但还不监听
func New(opts Options, log *slog.Logger) (*Panel, error) {
	if log == nil {
		log = slog.Default()
	}
	if opts.Addr == "" {
		opts.Addr = "127.0.0.1:18090"
	}
	if opts.LeaseTTL <= 0 {
		opts.LeaseTTL = 60 * time.Second
	}
	if opts.JobTTL <= 0 {
		opts.JobTTL = 5 * time.Minute
	}
	if opts.HeartbeatSec <= 0 {
		opts.HeartbeatSec = 15
	}
	priv, err := loadOrCreateKey(opts.KeyDir)
	if err != nil {
		return nil, err
	}
	p := &Panel{
		opt:       opts,
		log:       log,
		priv:      priv,
		pub:       priv.Public().(ed25519.PublicKey),
		enroll:    map[string]bool{},
		nodes:     map[string]*node{},
		tokens:    map[string]string{},
		jobs:      map[string]*job{},
		artifacts: map[string]*artifactEntry{},
		approvals: map[string]*approvalRecord{},
		notify:    make(chan struct{}, 1),
	}
	if opts.EnrollmentToken != "" {
		p.enroll[opts.EnrollmentToken] = false
	}
	if opts.ArtifactDir != "" {
		if err := p.loadArtifacts(opts.ArtifactDir); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// Start 开始监听并启动租约回收
func (p *Panel) Start() error {
	ln, err := net.Listen("tcp", p.opt.Addr)
	if err != nil {
		return err
	}
	p.listener = ln
	p.server = &http.Server{Handler: p.Handler()}
	ctx, cancel := context.WithCancel(context.Background())
	p.stop = cancel
	go p.reapLoop(ctx)
	go func() {
		if err := p.server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			p.log.Error("mock panel serve failed", "err", err)
		}
	}()
	p.log.Info("mock panel listening", "addr", p.Addr(), "artifacts", len(p.artifacts))
	return nil
}

// Close 停止监听
func (p *Panel) Close() error {
	if p.stop != nil {
		p.stop()
	}
	if p.server == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return p.server.Shutdown(ctx)
}

// Addr 实际监听地址
func (p *Panel) Addr() string {
	if p.listener == nil {
		return p.opt.Addr
	}
	return p.listener.Addr().String()
}

// URL 面板地址
func (p *Panel) URL() string {
	return "http://" + p.Addr()
}

// CreateJob 为指定制品创建一个部署任务，返回任务 ID
func (p *Panel) CreateJob(app, version string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.artifacts[app+artifact.Sep+version]
	if a == nil {
		return "", fmt.Errorf("no artifact for %s %s", app, version)
	}
	p.nextJob++
	id := fmt.Sprintf("job-%04d", p.nextJob)
	p.jobs[id] = &job{
		ID:        id,
		Type:      api.TypeDeploy,
		App:       a.App,
		Version:   a.Version,
		Recipe:    a.Recipe,
		Status:    StatusPending,
		CreatedAt: time.Now(),
	}
	p.order = append(p.order, id)
	select {
	case p.notify <- struct{}{}:
	default:
	}
	p.log.Info("job created", "job", id, "type", api.TypeDeploy, "app", a.App, "version", a.Version)
	return id, nil
}

// CreateOpsJob 创建一个运维任务，返回任务 ID
func (p *Panel) CreateOpsJob(task api.OpsTask) (string, error) {
	if err := task.Validate(); err != nil {
		return "", err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextJob++
	id := fmt.Sprintf("job-%04d", p.nextJob)
	cp := task
	p.jobs[id] = &job{
		ID:        id,
		Type:      api.TypeOps,
		Ops:       &cp,
		Status:    StatusPending,
		CreatedAt: time.Now(),
	}
	p.order = append(p.order, id)
	select {
	case p.notify <- struct{}{}:
	default:
	}
	p.log.Info("job created", "job", id, "type", api.TypeOps, "mode", task.Mode, "tool", task.Tool)
	return id, nil
}

// JobView 面板侧看到的任务
type JobView struct {
	ID         string            `json:"id"`
	Type       string            `json:"type"`
	App        string            `json:"app,omitempty"`
	Version    string            `json:"version,omitempty"`
	Ops        *api.OpsTask      `json:"ops,omitempty"`
	Status     string            `json:"status"`
	AgentID    string            `json:"agent_id"`
	Attempt    int               `json:"attempt"`
	CreatedAt  time.Time         `json:"created_at"`
	StartedAt  *time.Time        `json:"started_at,omitempty"`
	FinishedAt *time.Time        `json:"finished_at,omitempty"`
	Summary    string            `json:"summary"`
	Error      string            `json:"error"`
	Rollback   *api.RollbackInfo `json:"rollback,omitempty"`
	Stages     []api.Event       `json:"stages"`
}

// NodeView 面板侧看到的节点
type NodeView struct {
	AgentID       string       `json:"agent_id"`
	Hostname      string       `json:"hostname"`
	Os            string       `json:"os"`
	Arch          string       `json:"arch"`
	AgentVersion  string       `json:"agent_version"`
	Roles         []string     `json:"roles"`
	Tags          []string     `json:"tags"`
	Status        string       `json:"status"`
	LastHeartbeat *time.Time   `json:"last_heartbeat,omitempty"`
	Metrics       *api.Metrics `json:"metrics,omitempty"`
}

// ArtifactView 面板侧看到的制品
type ArtifactView struct {
	ID       string `json:"id"`
	App      string `json:"app"`
	Version  string `json:"version"`
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
	Executor string `json:"executor"`
	Strategy string `json:"strategy"`
}

// Jobs 全部任务，按创建顺序
func (p *Panel) Jobs() []JobView {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]JobView, 0, len(p.order))
	for _, id := range p.order {
		if j := p.jobs[id]; j != nil {
			out = append(out, view(j))
		}
	}
	return out
}

// Job 单个任务
func (p *Panel) Job(id string) (JobView, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	j := p.jobs[id]
	if j == nil {
		return JobView{}, false
	}
	return view(j), true
}

// Nodes 全部节点；超过 45 秒没有心跳的记为离线
func (p *Panel) Nodes() []NodeView {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]NodeView, 0, len(p.nodes))
	for _, n := range p.nodes {
		v := NodeView{AgentID: n.ID, Hostname: n.Hostname, Os: n.Os, Arch: n.Arch, AgentVersion: n.AgentVersion,
			Roles: append([]string(nil), n.Roles...), Tags: n.Tags, Metrics: n.Metrics}
		v.Status = "offline"
		if time.Since(n.LastHeartbeat) < 45*time.Second && !n.LastHeartbeat.IsZero() {
			v.Status = "online"
			t := n.LastHeartbeat
			v.LastHeartbeat = &t
		}
		out = append(out, v)
	}
	return out
}

// Artifacts 全部制品
func (p *Panel) Artifacts() []ArtifactView {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]ArtifactView, 0, len(p.artifacts))
	for _, a := range p.artifacts {
		out = append(out, ArtifactView{ID: a.ID, App: a.App, Version: a.Version, SHA256: a.SHA256, Size: a.Size,
			Executor: a.Recipe.Executor, Strategy: a.Recipe.Host.Strategy})
	}
	return out
}

// Recipe 某个制品对应的 recipe
func (p *Panel) Recipe(app, version string) (api.Recipe, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.artifacts[app+artifact.Sep+version]
	if a == nil {
		return api.Recipe{}, false
	}
	return a.Recipe, true
}

// Handler 路由
func (p *Panel) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/agent/v1/register", p.handleRegister)
	mux.HandleFunc("POST /api/agent/v1/heartbeat", p.auth(p.handleHeartbeat))
	mux.HandleFunc("POST /api/agent/v1/jobs/claim", p.auth(p.handleClaim))
	mux.HandleFunc("POST /api/agent/v1/jobs/{id}/lease", p.auth(p.handleLease))
	mux.HandleFunc("POST /api/agent/v1/jobs/{id}/events", p.auth(p.handleEvents))
	mux.HandleFunc("POST /api/agent/v1/jobs/{id}/logs", p.auth(p.handleLogs))
	mux.HandleFunc("POST /api/agent/v1/jobs/{id}/complete", p.auth(p.handleComplete))
	mux.HandleFunc("POST /api/agent/v1/jobs/{id}/approvals", p.auth(p.handleCreateApproval))
	mux.HandleFunc("GET /api/agent/v1/jobs/{id}/approvals/{approvalId}", p.auth(p.handleGetApproval))
	mux.HandleFunc("GET /api/agent/v1/artifacts/{id}/download", p.auth(p.handleDownload))
	mux.HandleFunc("GET /api/panel/v1/deployments", p.handleList)
	mux.HandleFunc("POST /api/panel/v1/deployments", p.handleCreate)
	mux.HandleFunc("GET /api/panel/v1/deployments/{id}", p.handleGet)
	mux.HandleFunc("GET /api/panel/v1/deployments/{id}/logs", p.handleGetLogs)
	mux.HandleFunc("GET /api/panel/v1/nodes", p.handleNodes)
	mux.HandleFunc("GET /api/panel/v1/artifacts", p.handleListArtifacts)
	mux.HandleFunc("GET /api/panel/v1/approvals", p.handleListApprovals)
	mux.HandleFunc("GET /api/panel/v1/jobs", p.handleList)
	mux.HandleFunc("POST /api/panel/v1/jobs", p.handleCreateOps)
	mux.HandleFunc("POST /api/panel/v1/approvals/{id}/approve", p.handleDecideApproval(true))
	mux.HandleFunc("POST /api/panel/v1/approvals/{id}/reject", p.handleDecideApproval(false))
	return logRequests(p.log, mux)
}

// ---------- Agent 端点 ----------

func (p *Panel) auth(next func(http.ResponseWriter, *http.Request, *node)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		p.mu.Lock()
		n := p.nodes[p.tokens[token]]
		p.mu.Unlock()
		if token == "" || n == nil {
			writeError(w, http.StatusUnauthorized, "invalid agent token")
			return
		}
		next(w, r, n)
	}
}

func (p *Panel) handleRegister(w http.ResponseWriter, r *http.Request) {
	var req api.RegisterRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.enroll[req.EnrollmentToken]; !ok || p.enroll[req.EnrollmentToken] {
		writeError(w, http.StatusUnauthorized, "enrollment token is invalid or already used")
		return
	}
	p.enroll[req.EnrollmentToken] = true

	agentID := "agent_" + randHex(4)
	token := randHex(16)
	roles := normalizeRoles(req.Roles)
	p.nodes[agentID] = &node{ID: agentID, Hostname: req.Hostname, Os: req.Os, Arch: req.Arch, AgentVersion: req.AgentVersion, Roles: roles, Tags: req.Tags, Token: token}
	p.tokens[token] = agentID
	p.log.Info("agent registered", "agent", agentID, "hostname", req.Hostname)
	writeJSON(w, http.StatusOK, api.RegisterResponse{
		AgentID:              agentID,
		Token:                token,
		PanelPublicKey:       hex.EncodeToString(p.pub),
		HeartbeatIntervalSec: p.opt.HeartbeatSec,
	})
}

func (p *Panel) handleHeartbeat(w http.ResponseWriter, r *http.Request, n *node) {
	var req api.HeartbeatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	m := req.Metrics
	p.mu.Lock()
	n.LastHeartbeat = time.Now()
	n.Metrics = &m
	if len(req.Roles) > 0 {
		n.Roles = normalizeRoles(req.Roles)
	}
	p.mu.Unlock()
	writeJSON(w, http.StatusOK, api.HeartbeatResponse{HeartbeatIntervalSec: p.opt.HeartbeatSec})
}

// handleClaim 长轮询：有待领任务立即返回，否则最多挂起 wait 秒后返回 204
func (p *Panel) handleClaim(w http.ResponseWriter, r *http.Request, n *node) {
	wait := 25 * time.Second
	if s, err := strconv.Atoi(r.URL.Query().Get("wait")); err == nil && s >= 0 && s <= 25 {
		wait = time.Duration(s) * time.Second
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		p.mu.Lock()
		var claimed *job
		for _, id := range p.order {
			c := p.jobs[id]
			if c.Status == StatusPending && roleAllows(n.Roles, jobType(c)) {
				claimed = c
				break
			}
		}
		if claimed != nil {
			claimed.Status = StatusClaimed
			claimed.AgentID = n.ID
			claimed.StartedAt = time.Now()
			claimed.LeaseUntil = time.Now().Add(p.opt.LeaseTTL)
			out := p.signedJob(claimed)
			p.mu.Unlock()
			p.log.Debug("job claimed", "job", claimed.ID, "agent", n.ID)
			writeJSON(w, http.StatusOK, out)
			return
		}
		p.mu.Unlock()
		select {
		case <-p.notify:
		case <-timer.C:
			w.WriteHeader(http.StatusNoContent)
			return
		case <-r.Context().Done():
			return
		}
	}
}

func (p *Panel) handleLease(w http.ResponseWriter, r *http.Request, n *node) {
	p.mu.Lock()
	defer p.mu.Unlock()
	j := p.jobs[r.PathValue("id")]
	if j == nil || j.AgentID != n.ID || !active(j.Status) {
		writeError(w, http.StatusConflict, "job is not running on this agent")
		return
	}
	j.Status = StatusRunning
	j.LeaseUntil = time.Now().Add(p.opt.LeaseTTL)
	w.WriteHeader(http.StatusNoContent)
}

func (p *Panel) handleEvents(w http.ResponseWriter, r *http.Request, n *node) {
	var e api.Event
	if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	j := p.jobs[r.PathValue("id")]
	if j == nil || j.AgentID != n.ID || !active(j.Status) {
		writeError(w, http.StatusConflict, "job is not running on this agent")
		return
	}
	if e.At == 0 {
		e.At = time.Now().UnixMilli()
	}
	j.Events = append(j.Events, e)
	j.Status = StatusRunning
	w.WriteHeader(http.StatusNoContent)
}

func (p *Panel) handleLogs(w http.ResponseWriter, r *http.Request, n *node) {
	var req struct {
		Lines []string `json:"lines"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	j := p.jobs[r.PathValue("id")]
	if j == nil || j.AgentID != n.ID {
		writeError(w, http.StatusConflict, "job does not belong to this agent")
		return
	}
	j.Logs = append(j.Logs, req.Lines...)
	if len(j.Logs) > logCap {
		j.Logs = append([]string(nil), j.Logs[len(j.Logs)-logCap:]...)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (p *Panel) handleComplete(w http.ResponseWriter, r *http.Request, n *node) {
	var res api.CompleteRequest
	if err := json.NewDecoder(r.Body).Decode(&res); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if res.Status != api.StatusSucceeded && res.Status != api.StatusFailed {
		writeError(w, http.StatusBadRequest, "status must be succeeded or failed")
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	j := p.jobs[r.PathValue("id")]
	if j == nil || j.AgentID != n.ID {
		writeError(w, http.StatusConflict, "job does not belong to this agent")
		return
	}
	if !active(j.Status) {
		writeError(w, http.StatusConflict, "job is already "+j.Status)
		return
	}
	j.Status = res.Status
	j.FinishedAt = time.Now()
	j.Result = &res
	p.log.Debug("job finished", "job", j.ID, "status", j.Status, "error", res.Error)
	w.WriteHeader(http.StatusNoContent)
}

func (p *Panel) handleCreateApproval(w http.ResponseWriter, r *http.Request, n *node) {
	var req api.ApprovalRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.PlanHash == "" || req.Tool == "" {
		writeError(w, http.StatusBadRequest, "plan_hash and tool are required")
		return
	}
	jobID := r.PathValue("id")
	p.mu.Lock()
	defer p.mu.Unlock()
	j := p.jobs[jobID]
	if j == nil || j.AgentID != n.ID || !active(j.Status) {
		writeError(w, http.StatusConflict, "job is not running on this agent")
		return
	}
	for _, id := range p.approvalOrder {
		a := p.approvals[id]
		if a.JobID == jobID && a.Req.PlanHash == req.PlanHash {
			writeJSON(w, http.StatusOK, api.ApprovalCreateResponse{ApprovalID: a.ID, Status: a.Status})
			return
		}
	}
	p.nextApproval++
	id := fmt.Sprintf("apr-%04d", p.nextApproval)
	req.TaskID = jobID
	req.AgentID = n.ID
	rec := &approvalRecord{ID: id, JobID: jobID, AgentID: n.ID, Req: req, Status: api.ApprovalPending, CreatedAt: time.Now()}
	if p.opt.AutoApprove {
		rec.Status = api.ApprovalApproved
		rec.Approver = "mock-auto"
		rec.DecidedAt = time.Now()
	}
	p.approvals[id] = rec
	p.approvalOrder = append(p.approvalOrder, id)
	p.log.Info("approval requested", "approval", id, "job", jobID, "tool", req.Tool, "risk", req.RiskLevel, "status", rec.Status)
	writeJSON(w, http.StatusCreated, api.ApprovalCreateResponse{ApprovalID: id, Status: rec.Status})
}

func (p *Panel) handleGetApproval(w http.ResponseWriter, r *http.Request, n *node) {
	p.mu.Lock()
	defer p.mu.Unlock()
	jobID := r.PathValue("id")
	j := p.jobs[jobID]
	if j == nil || j.AgentID != n.ID {
		writeError(w, http.StatusConflict, "job does not belong to this agent")
		return
	}
	a := p.approvals[r.PathValue("approvalId")]
	if a == nil || a.JobID != jobID {
		writeError(w, http.StatusNotFound, "approval not found")
		return
	}
	writeJSON(w, http.StatusOK, api.ApprovalStatusResponse{ApprovalID: a.ID, Status: a.Status, Approver: a.Approver, Reason: a.Reason})
}

func (p *Panel) handleListApprovals(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, p.Approvals())
}

func (p *Panel) handleDecideApproval(approved bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Approver string `json:"approver"`
			Reason   string `json:"reason"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Approver == "" {
			req.Approver = "panel"
		}
		if err := p.DecideApproval(r.PathValue("id"), approved, req.Approver, req.Reason); err != nil {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// Approvals 全部审批记录
func (p *Panel) Approvals() []ApprovalView {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]ApprovalView, 0, len(p.approvalOrder))
	for _, id := range p.approvalOrder {
		a := p.approvals[id]
		if a == nil {
			continue
		}
		v := ApprovalView{ID: a.ID, JobID: a.JobID, AgentID: a.AgentID, PlanHash: a.Req.PlanHash, Tool: a.Req.Tool,
			Params: a.Req.Params, RiskLevel: a.Req.RiskLevel, ActionSummary: a.Req.ActionSummary,
			DryrunResult: a.Req.DryrunResult, AffectedPaths: a.Req.AffectedPaths,
			Status: a.Status, Approver: a.Approver, Reason: a.Reason, CreatedAt: a.CreatedAt}
		if !a.DecidedAt.IsZero() {
			t := a.DecidedAt
			v.DecidedAt = &t
		}
		out = append(out, v)
	}
	return out
}

// DecideApproval 人工同意或拒绝一个待审批请求
func (p *Panel) DecideApproval(id string, approved bool, approver, reason string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.approvals[id]
	if a == nil {
		return fmt.Errorf("approval %s not found", id)
	}
	if a.Status != api.ApprovalPending {
		return fmt.Errorf("approval %s is already %s", id, a.Status)
	}
	if approved {
		a.Status = api.ApprovalApproved
	} else {
		a.Status = api.ApprovalRejected
	}
	a.Approver = approver
	a.Reason = reason
	a.DecidedAt = time.Now()
	p.log.Info("approval decided", "approval", id, "status", a.Status, "approver", approver)
	return nil
}

func (p *Panel) handleDownload(w http.ResponseWriter, r *http.Request, _ *node) {
	p.mu.Lock()
	a := p.artifacts[r.PathValue("id")]
	p.mu.Unlock()
	if a == nil {
		writeError(w, http.StatusNotFound, "artifact not found")
		return
	}
	http.ServeFile(w, r, a.Path)
}

// ---------- 面板端点 ----------

func (p *Panel) handleList(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, p.Jobs())
}

func (p *Panel) handleCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		App     string `json:"app"`
		Version string `json:"version"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	id, err := p.CreateJob(req.App, req.Version)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"id": id})
}

func (p *Panel) handleCreateOps(w http.ResponseWriter, r *http.Request) {
	var task api.OpsTask
	if err := json.NewDecoder(r.Body).Decode(&task); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	id, err := p.CreateOpsJob(task)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"id": id})
}

func (p *Panel) handleGet(w http.ResponseWriter, r *http.Request) {
	v, ok := p.Job(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (p *Panel) handleGetLogs(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	j := p.jobs[r.PathValue("id")]
	var lines []string
	if j != nil {
		lines = append([]string(nil), j.Logs...)
	}
	p.mu.Unlock()
	if j == nil {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": j.ID, "lines": lines})
}

func (p *Panel) handleNodes(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, p.Nodes())
}

func (p *Panel) handleListArtifacts(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, p.Artifacts())
}

// ---------- 内部 ----------

// signedJob 组装带签名的任务。调用方必须已持有锁，且 recipe 已补全默认值。
func (p *Panel) signedJob(j *job) api.Job {
	out := api.Job{ID: j.ID, Attempt: j.Attempt + 1, Type: jobType(j), AgentID: j.AgentID, Exp: time.Now().Add(p.opt.JobTTL).Unix()}
	if jobType(j) == api.TypeOps {
		out.Ops = j.Ops
	} else {
		a := p.artifacts[j.App+artifact.Sep+j.Version]
		out.App = j.App
		out.Version = j.Version
		out.Artifact = api.Artifact{ID: a.ID, SHA256: a.SHA256, Size: a.Size, DownloadURL: p.URL() + "/api/agent/v1/artifacts/" + a.ID + "/download"}
		out.Recipe = j.Recipe
	}
	out.Signature = signer.Sign(p.priv, &out)
	return out
}

// reapLoop 回收租约过期的任务：重新排队，连续三次后判定失败
func (p *Panel) reapLoop(ctx context.Context) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.reap()
		}
	}
}

func (p *Panel) reap() {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, id := range p.order {
		j := p.jobs[id]
		if !active(j.Status) || !j.LeaseUntil.Before(now) {
			continue
		}
		j.Attempt++
		if j.Attempt >= maxAttempts {
			j.Status = api.StatusFailed
			j.FinishedAt = now
			j.Result = &api.CompleteRequest{Status: api.StatusFailed, Error: fmt.Sprintf("lease expired %d times", j.Attempt), FinishedAt: now.UnixMilli()}
		} else {
			j.Status = StatusPending
			j.AgentID = ""
		}
		j.Events = append(j.Events, api.Event{Stage: "lease", Status: api.EventFailed, At: now.UnixMilli(),
			Message: fmt.Sprintf("lease expired, attempt %d", j.Attempt)})
		p.log.Warn("job lease expired", "job", j.ID, "attempt", j.Attempt, "status", j.Status)
	}
}

func (p *Panel) loadArtifacts(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read artifacts %s: %w", dir, err)
	}
	for _, en := range entries {
		if en.IsDir() {
			continue
		}
		app, version, err := artifact.ParseFileName(en.Name())
		if err != nil {
			continue // 不是制品的文件一律忽略
		}
		path := filepath.Join(dir, en.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		recipe, err := p.recipeFor(dir, app, path)
		if err != nil {
			return fmt.Errorf("%s: %w", en.Name(), err)
		}
		sum := sha256.Sum256(data)
		a := &artifactEntry{ID: app + artifact.Sep + version, App: app, Version: version, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data)), Path: path, Recipe: recipe}
		p.artifacts[a.ID] = a
	}
	return nil
}

// recipeFor 优先用 <app>.recipe.json；没有时给出默认 recipe：Agent 自管进程，健康检查端口取制品 run.env 的 APP_PORT
func (p *Panel) recipeFor(dir, app, artifactPath string) (api.Recipe, error) {
	if data, err := os.ReadFile(filepath.Join(dir, app+".recipe.json")); err == nil {
		r, err := api.DecodeRecipe(data)
		if err != nil {
			return api.Recipe{}, err
		}
		return *r, nil
	} else if !os.IsNotExist(err) {
		return api.Recipe{}, err
	}

	f, err := os.Open(artifactPath)
	if err != nil {
		return api.Recipe{}, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return api.Recipe{}, err
	}
	port := 0
	if data, err := artifact.ReadFile(gz, artifact.EnvFile); err == nil {
		if kv, err := artifact.ParseEnv(data); err == nil {
			for _, e := range kv {
				if e.Key == "APP_PORT" {
					port, _ = strconv.Atoi(e.Value)
				}
			}
		}
	}
	if port == 0 {
		return api.Recipe{}, fmt.Errorf("run.env has no APP_PORT; provide %s.recipe.json", app)
	}
	r := DefaultRecipe(port)
	if err := r.Validate(); err != nil {
		return api.Recipe{}, err
	}
	return r, nil
}

// DefaultRecipe 没有提供 <app>.recipe.json 时使用的 recipe：Agent 自管进程，HTTP 健康检查指向 port。
// 宽松的间隔与重试次数、较小的磁盘要求都是为了方便在本机试跑。
func DefaultRecipe(port int) api.Recipe {
	return api.Recipe{
		Executor:       api.ExecutorHost,
		Host:           api.HostConfig{Strategy: api.StrategyProcess, Jar: "app.jar"},
		Healthcheck:    api.Healthcheck{Type: api.HealthHTTP, Port: port, Path: "/actuator/health", IntervalSec: 1, Retries: 15},
		Precheck:       api.Precheck{MinFreeDiskMB: 64},
		RetainReleases: 3,
	}
}

func loadOrCreateKey(dir string) (ed25519.PrivateKey, error) {
	if dir == "" {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		return priv, err
	}
	path := filepath.Join(dir, "panel.key")
	if seed, err := os.ReadFile(path); err == nil && len(seed) == ed25519.SeedSize {
		return ed25519.NewKeyFromSeed(seed), nil
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, priv.Seed(), 0o600); err != nil {
		return nil, err
	}
	return priv, nil
}

func active(status string) bool {
	return status == StatusClaimed || status == StatusRunning
}

func jobType(j *job) string {
	if j.Type == "" {
		return api.TypeDeploy
	}
	return j.Type
}

func normalizeRoles(roles []string) []string {
	if len(roles) == 0 {
		return []string{config.RoleDeploy}
	}
	seen := map[string]bool{}
	var out []string
	for _, r := range roles {
		switch r {
		case config.RoleDeploy, config.RoleOps:
			if !seen[r] {
				seen[r] = true
				out = append(out, r)
			}
		}
	}
	if len(out) == 0 {
		return []string{config.RoleDeploy}
	}
	return out
}

func roleAllows(roles []string, jobType string) bool {
	role := jobType
	if role == "" {
		role = config.RoleDeploy
	}
	if len(roles) == 0 {
		roles = []string{config.RoleDeploy}
	}
	for _, r := range roles {
		if r == role {
			return true
		}
	}
	return false
}

func view(j *job) JobView {
	v := JobView{ID: j.ID, Type: jobType(j), App: j.App, Version: j.Version, Ops: j.Ops, Status: j.Status, Attempt: j.Attempt, AgentID: j.AgentID,
		CreatedAt: j.CreatedAt, Stages: j.Events}
	if !j.StartedAt.IsZero() {
		v.StartedAt = &j.StartedAt
	}
	if !j.FinishedAt.IsZero() {
		v.FinishedAt = &j.FinishedAt
	}
	if j.Result != nil {
		v.Summary, v.Error, v.Rollback = j.Result.Summary, j.Result.Error, j.Result.Rollback
	}
	return v
}

func logRequests(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
		if strings.HasPrefix(r.URL.Path, "/api/agent/") && !strings.HasSuffix(r.URL.Path, "/heartbeat") {
			log.Debug("agent request", "method", r.Method, "path", r.URL.Path)
		}
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
