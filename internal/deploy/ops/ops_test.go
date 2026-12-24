package ops

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/geelato/deploy-agent/internal/deploy/api"
	"github.com/geelato/deploy-agent/internal/deploy/audit"
	"github.com/geelato/deploy-agent/internal/deploy/config"
	"github.com/geelato/deploy-agent/internal/deploy/ops/safety"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

type recReporter struct {
	events []api.Event
	logs   []string
}

func (r *recReporter) Event(stage, status, message string) {
	r.events = append(r.events, api.Event{Stage: stage, Status: status, Message: message})
}
func (r *recReporter) Log(line string) { r.logs = append(r.logs, line) }

func (r *recReporter) has(stage, status string) bool {
	for _, e := range r.events {
		if e.Stage == stage && e.Status == status {
			return true
		}
	}
	return false
}

type fakeLLM struct {
	decision *safety.Decision
	err      error
	calls    int
}

func (f *fakeLLM) Decide(_ context.Context, _ string, _ []map[string]any) (*safety.Decision, error) {
	f.calls++
	return f.decision, f.err
}

type fakeApprover struct {
	approved bool
	reason   string
	requests []*safety.ApprovalRequest
}

func (f *fakeApprover) Request(_ context.Context, req *safety.ApprovalRequest) (*safety.ApprovalResult, error) {
	f.requests = append(f.requests, req)
	return &safety.ApprovalResult{Approved: f.approved, Approver: "tester", Reason: f.reason}, nil
}

func newOpsService(t *testing.T, dir string, opt Options) *Service {
	t.Helper()
	cfg := config.Default().Ops
	cfg.Safety.WhitelistPaths = []string{dir}
	al, err := audit.NewLogger(filepath.Join(t.TempDir(), "audit.db"), quiet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { al.Close() })
	svc, err := NewService(cfg, al, opt, quiet)
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func TestToolModeRunsAndReportsStages(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.log"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc := newOpsService(t, dir, Options{})
	rep := &recReporter{}
	job := &api.Job{ID: "job-ops-1", Type: api.TypeOps, AgentID: "agent_1", Ops: &api.OpsTask{
		Mode: api.OpsModeTool, Tool: "disk_usage_check", Params: map[string]any{"path": dir, "top": 5},
	}}
	res := svc.Run(context.Background(), job, rep)
	if res.Status != api.StatusSucceeded || !strings.Contains(res.Summary, "scanned") {
		t.Fatalf("result: %+v events: %+v", res, rep.events)
	}
	if !rep.has(api.StageValidate, api.EventSucceeded) || !rep.has(api.StageExecute, api.EventSucceeded) {
		t.Fatalf("missing stage events: %+v", rep.events)
	}
	if rep.has(api.StageApproval, api.EventStarted) {
		t.Fatalf("low-risk tool should not need approval: %+v", rep.events)
	}
}

func TestToolModeRespectsWhitelist(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	svc := newOpsService(t, dir, Options{})
	rep := &recReporter{}
	job := &api.Job{ID: "job-ops-2", Type: api.TypeOps, AgentID: "agent_1", Ops: &api.OpsTask{
		Mode: api.OpsModeTool, Tool: "disk_usage_check", Params: map[string]any{"path": outside},
	}}
	res := svc.Run(context.Background(), job, rep)
	if res.Status != api.StatusFailed || !strings.Contains(res.Error, "not in whitelist") {
		t.Fatalf("result: %+v events: %+v", res, rep.events)
	}
}

func TestLLMModeUsesDecisionAndBlocksBlockedPatterns(t *testing.T) {
	dir := t.TempDir()
	llm := &fakeLLM{decision: &safety.Decision{ToolName: "disk_usage_check", Params: map[string]any{"path": dir}}}
	svc := newOpsService(t, dir, Options{LLM: llm})
	rep := &recReporter{}
	job := &api.Job{ID: "job-ops-3", Type: api.TypeOps, AgentID: "agent_1", Ops: &api.OpsTask{
		Mode: api.OpsModeLLM, Description: "查看磁盘占用",
	}}
	res := svc.Run(context.Background(), job, rep)
	if res.Status != api.StatusSucceeded || llm.calls != 1 {
		t.Fatalf("result: %+v llm calls %d", res, llm.calls)
	}

	blockedLLM := &fakeLLM{decision: &safety.Decision{ToolName: "clean_logs", Params: map[string]any{"path": dir, "pattern": "rm -rf"}}}
	svc2 := newOpsService(t, dir, Options{LLM: blockedLLM})
	res2 := svc2.Run(context.Background(), &api.Job{ID: "job-ops-4", Type: api.TypeOps, Ops: &api.OpsTask{Mode: api.OpsModeLLM, Description: "清理"}}, &recReporter{})
	if res2.Status != api.StatusFailed || !strings.Contains(res2.Error, "blocked pattern") {
		t.Fatalf("blocked result: %+v", res2)
	}
}

func TestLLMModeErrorFailsCleanly(t *testing.T) {
	dir := t.TempDir()
	svc := newOpsService(t, dir, Options{LLM: &fakeLLM{err: errors.New("llm down")}})
	res := svc.Run(context.Background(), &api.Job{ID: "job-ops-5", Type: api.TypeOps,
		Ops: &api.OpsTask{Mode: api.OpsModeLLM, Description: "anything"}}, &recReporter{})
	if res.Status != api.StatusFailed || !strings.Contains(res.Error, "llm down") {
		t.Fatalf("result: %+v", res)
	}
}

func TestHighRiskRequiresApprovalAndRespectsRejection(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default().Ops
	cfg.Safety.WhitelistPaths = []string{dir}
	cfg.Safety.AllowedServices = []string{"demo-svc"}
	al, err := audit.NewLogger(filepath.Join(t.TempDir(), "audit.db"), quiet)
	if err != nil {
		t.Fatal(err)
	}
	defer al.Close()
	approver := &fakeApprover{approved: false, reason: "not now"}
	svc, err := NewService(cfg, al, Options{Approver: approver}, quiet)
	if err != nil {
		t.Fatal(err)
	}
	rep := &recReporter{}
	job := &api.Job{ID: "job-ops-6", Type: api.TypeOps, AgentID: "agent_1", Ops: &api.OpsTask{
		Mode: api.OpsModeTool, Tool: "service_restart",
		Params: map[string]any{"service_name": "demo-svc", "action": "restart"},
	}}
	res := svc.Run(context.Background(), job, rep)
	if res.Status != api.StatusFailed || !strings.Contains(res.Error, "approval rejected") {
		t.Fatalf("result: %+v events: %+v", res, rep.events)
	}
	if len(approver.requests) != 1 || approver.requests[0].RiskLevel != "HIGH" {
		t.Fatalf("approval requests: %+v", approver.requests)
	}
	if !rep.has(api.StageDryRun, api.EventSucceeded) || !rep.has(api.StageApproval, api.EventFailed) {
		t.Fatalf("events: %+v", rep.events)
	}
	if rep.has(api.StageExecute, api.EventStarted) {
		t.Fatalf("rejected task must not execute: %+v", rep.events)
	}
}

func TestServiceRestartRejectsServicesOutsideAllowlist(t *testing.T) {
	dir := t.TempDir()
	svc := newOpsService(t, dir, Options{})
	res := svc.Run(context.Background(), &api.Job{ID: "job-ops-7", Type: api.TypeOps, Ops: &api.OpsTask{
		Mode: api.OpsModeTool, Tool: "service_restart", Params: map[string]any{"service_name": "sshd", "action": "restart"},
	}}, &recReporter{})
	if res.Status != api.StatusFailed || !strings.Contains(res.Error, "allowed_services") {
		t.Fatalf("result: %+v", res)
	}
}
