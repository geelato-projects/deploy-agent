// Package ops 执行运维任务：LLM 决策或显式指定工具，经安全管线校验、Dry-run、审批后执行。
package ops

import (
	"context"
	"log/slog"
	"time"

	"github.com/geelato/deploy-agent/internal/deploy/api"
	"github.com/geelato/deploy-agent/internal/deploy/audit"
	"github.com/geelato/deploy-agent/internal/deploy/config"
	"github.com/geelato/deploy-agent/internal/deploy/ops/llm"
	"github.com/geelato/deploy-agent/internal/deploy/ops/mcp"
	"github.com/geelato/deploy-agent/internal/deploy/ops/safety"
	"github.com/geelato/deploy-agent/internal/deploy/ops/tools"
)

// Options 运维服务可选依赖（测试可注入）
type Options struct {
	LLM        safety.LLMCaller
	Approver   safety.Approver
	JobTimeout time.Duration
}

// Service 运维任务执行器
type Service struct {
	cfg       config.OpsConfig
	safetyCfg safety.Config
	host      *mcp.Host
	llm       safety.LLMCaller
	approver  safety.Approver
	audit     *audit.Logger
	log       *slog.Logger
	timeout   time.Duration
}

// NewService 初始化工具集、LLM 路由与安全配置
func NewService(cfg config.OpsConfig, auditLog *audit.Logger, opt Options, log *slog.Logger) (*Service, error) {
	if log == nil {
		log = slog.Default()
	}
	host := mcp.NewHost(log)
	safetyCfg := safety.Config{
		DryRunEnabled:      cfg.Safety.DryRunEnabled,
		WhitelistPaths:     cfg.Safety.WhitelistPaths,
		BlockedPatterns:    cfg.Safety.BlockedPatterns,
		ApprovalRiskLevels: cfg.Safety.ApprovalRiskLevels,
		SandboxDir:         cfg.Safety.SandboxDir,
		AllowedServices:    cfg.Safety.AllowedServices,
	}
	tools.RegisterAll(host, safetyCfg)

	llmCaller := opt.LLM
	if llmCaller == nil {
		router, err := llm.NewRouterWithLogger(&cfg.LLM, log)
		if err != nil {
			return nil, err
		}
		llmCaller = router
	}
	return &Service{
		cfg:       cfg,
		safetyCfg: safetyCfg,
		host:      host,
		llm:       llmCaller,
		approver:  opt.Approver,
		audit:     auditLog,
		log:       log,
		timeout:   opt.JobTimeout,
	}, nil
}

// SetApprover 注入审批器（面板客户端在注册后创建）
func (s *Service) SetApprover(a safety.Approver) { s.approver = a }

// Run 执行一个运维任务并返回终态
func (s *Service) Run(ctx context.Context, job *api.Job, rep safety.Reporter) api.CompleteRequest {
	res := api.CompleteRequest{Status: api.StatusFailed, StartedAt: time.Now().UnixMilli()}
	started := time.Now()
	if job.Ops == nil {
		res.Error = "ops payload is missing"
		res.FinishedAt = time.Now().UnixMilli()
		return res
	}
	s.log.Debug("ops job start", "job", job.ID, "agent", job.AgentID, "mode", job.Ops.Mode,
		"tool", job.Ops.Tool, "timeout_sec", job.Ops.TimeoutSec)
	timeout := s.timeout
	if job.Ops.TimeoutSec > 0 {
		timeout = time.Duration(job.Ops.TimeoutSec) * time.Second
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	pipeline := safety.NewPipeline(s.safetyCfg, s.host, s.audit, job.AgentID, s.log)
	pipeline.SetLLM(s.llm)
	pipeline.SetApprover(s.approver)
	pipeline.SetReporter(rep)

	input := &safety.TaskInput{
		TaskID:           job.ID,
		Description:      job.Ops.Description,
		ModelRoutingHint: job.Ops.ModelRoutingHint,
	}
	if job.Ops.Mode == api.OpsModeTool {
		input.Decision = &safety.Decision{
			ToolName:  job.Ops.Tool,
			Params:    job.Ops.Params,
			Reasoning: "explicit tool invocation",
		}
	}
	outcome := pipeline.Execute(ctx, input)
	if outcome.Status == "SUCCESS" {
		res.Status = api.StatusSucceeded
		res.Summary = outcome.Summary
		if len(outcome.Output) > 0 {
			rep.Log("output: " + string(outcome.Output))
		}
	} else {
		res.Status = api.StatusFailed
		res.Error = outcome.Error
		if res.Error == "" {
			res.Error = "ops task failed"
		}
	}
	res.FinishedAt = time.Now().UnixMilli()
	s.log.Debug("ops job finish", "job", job.ID, "status", res.Status, "duration_ms",
		time.Since(started).Milliseconds(), "err", res.Error)
	return res
}
