package ops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/geelato/deploy-agent/internal/deploy/api"
	"github.com/geelato/deploy-agent/internal/deploy/ops/safety"
	"github.com/geelato/deploy-agent/internal/deploy/panelclient"
)

// PanelApprover 通过面板 REST 接口创建审批并轮询结果
type PanelApprover struct {
	client   *panelclient.Client
	interval time.Duration
	timeout  time.Duration
	log      *slog.Logger
}

// NewPanelApprover 创建 REST 审批器
func NewPanelApprover(client *panelclient.Client, interval, timeout time.Duration, log ...*slog.Logger) *PanelApprover {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	var logger *slog.Logger
	if len(log) > 0 {
		logger = log[0]
	}
	return &PanelApprover{client: client, interval: interval, timeout: timeout, log: logger}
}

// Request 提交审批并阻塞等待结果，等待期间由任务租约续期协程维持占用
func (a *PanelApprover) Request(ctx context.Context, req *safety.ApprovalRequest) (*safety.ApprovalResult, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()

	body := &api.ApprovalRequest{
		TaskID:        req.TaskID,
		AgentID:       req.AgentID,
		PlanHash:      planHash(req.Tool, req.Params),
		Tool:          req.Tool,
		Params:        req.Params,
		RiskLevel:     req.RiskLevel,
		ActionSummary: req.ActionSummary,
		DryrunResult:  req.DryrunResult,
		AffectedPaths: req.AffectedPaths,
	}
	created, err := a.client.CreateApproval(ctx, req.TaskID, body)
	if err != nil {
		if a.log != nil {
			a.log.Debug("approval create failed", "task", req.TaskID, "tool", req.Tool, "risk", req.RiskLevel, "err", err)
		}
		return nil, fmt.Errorf("create approval: %w", err)
	}
	if a.log != nil {
		a.log.Debug("approval created", "task", req.TaskID, "tool", req.Tool, "risk", req.RiskLevel,
			"approval_id", created.ApprovalID, "status", created.Status)
	}
	switch created.Status {
	case api.ApprovalApproved:
		return &safety.ApprovalResult{Approved: true}, nil
	case api.ApprovalRejected:
		return &safety.ApprovalResult{Approved: false, Reason: "rejected"}, nil
	}

	started := time.Now()
	ticker := time.NewTicker(a.interval)
	defer ticker.Stop()
	polls := 0
	for {
		select {
		case <-ctx.Done():
			if a.log != nil {
				a.log.Debug("approval wait timeout", "task", req.TaskID, "approval_id", created.ApprovalID,
					"polls", polls, "duration_ms", time.Since(started).Milliseconds(), "err", ctx.Err())
			}
			return nil, fmt.Errorf("approval timed out or cancelled: %w", ctx.Err())
		case <-ticker.C:
		}
		polls++
		st, err := a.client.GetApproval(ctx, req.TaskID, created.ApprovalID)
		if err != nil {
			if a.log != nil {
				a.log.Debug("approval query failed", "task", req.TaskID, "approval_id", created.ApprovalID, "polls", polls, "err", err)
			}
			return nil, fmt.Errorf("query approval: %w", err)
		}
		if a.log != nil && st.Status != api.ApprovalPending {
			a.log.Debug("approval decided", "task", req.TaskID, "approval_id", created.ApprovalID,
				"status", st.Status, "approver", st.Approver, "polls", polls,
				"duration_ms", time.Since(started).Milliseconds())
		}
		switch st.Status {
		case api.ApprovalApproved:
			return &safety.ApprovalResult{Approved: true, Approver: st.Approver, Reason: st.Reason}, nil
		case api.ApprovalRejected, api.ApprovalExpired:
			return &safety.ApprovalResult{Approved: false, Approver: st.Approver, Reason: st.Reason}, nil
		}
	}
}

func planHash(tool string, params map[string]any) string {
	raw, _ := json.Marshal(struct {
		Tool   string         `json:"tool"`
		Params map[string]any `json:"params"`
	}{tool, params})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
