package poller_test

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/geelato/deploy-agent/internal/deploy/api"
	"github.com/geelato/deploy-agent/internal/deploy/config"
	"github.com/geelato/deploy-agent/internal/deploy/mockpanel"
	"github.com/geelato/deploy-agent/internal/deploy/poller"
)

func TestAgentRegistersRolesAndRunsOpsToolTask(t *testing.T) {
	h := newHarness(t)
	root := filepath.Dir(h.cfg.Paths.DataDir)
	h.cfg.Agent.Roles = []string{config.RoleDeploy, config.RoleOps}
	h.cfg.Ops.Safety.WhitelistPaths = []string{root}

	_, _ = start(t, h, poller.Options{})
	waitFor(t, 15*time.Second, func() bool { return len(h.panel.Nodes()) == 1 })

	node := h.panel.Nodes()[0]
	if len(node.Roles) != 2 || node.Roles[0] != config.RoleDeploy || node.Roles[1] != config.RoleOps {
		t.Fatalf("registered roles: %+v", node.Roles)
	}

	id, err := h.panel.CreateOpsJob(api.OpsTask{
		Mode: api.OpsModeTool, Tool: "disk_usage_check", Params: map[string]any{"path": root, "top": 3},
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 15*time.Second, func() bool {
		v, _ := h.panel.Job(id)
		return v.Status == api.StatusSucceeded || v.Status == api.StatusFailed
	})
	view, _ := h.panel.Job(id)
	if view.Type != api.TypeOps || view.Status != api.StatusSucceeded || view.Summary == "" {
		t.Fatalf("ops job view: %+v", view)
	}
	hasValidate, hasExecute := false, false
	for _, e := range view.Stages {
		if e.Stage == api.StageValidate && e.Status == api.EventSucceeded {
			hasValidate = true
		}
		if e.Stage == api.StageExecute && e.Status == api.EventSucceeded {
			hasExecute = true
		}
	}
	if !hasValidate || !hasExecute {
		t.Fatalf("ops stages missing: %+v", view.Stages)
	}
}

func TestHighRiskOpsTaskWaitsForPanelApproval(t *testing.T) {
	h := newHarness(t)
	root := filepath.Dir(h.cfg.Paths.DataDir)
	h.cfg.Agent.Roles = []string{config.RoleOps}
	h.cfg.Ops.Safety.WhitelistPaths = []string{root}
	h.cfg.Ops.Safety.AllowedServices = []string{"demo-svc"}
	h.cfg.Ops.PollIntervalSec = 1

	_, _ = start(t, h, poller.Options{})
	waitFor(t, 15*time.Second, func() bool { return len(h.panel.Nodes()) == 1 })

	id, err := h.panel.CreateOpsJob(api.OpsTask{
		Mode: api.OpsModeTool, Tool: "service_restart",
		Params: map[string]any{"service_name": "demo-svc", "action": "restart"},
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 15*time.Second, func() bool { return len(h.panel.Approvals()) == 1 })
	approvals := h.panel.Approvals()
	if approvals[0].Status != api.ApprovalPending || approvals[0].RiskLevel != "HIGH" || approvals[0].Tool != "service_restart" {
		t.Fatalf("approval: %+v", approvals[0])
	}
	if err := h.panel.DecideApproval(approvals[0].ID, false, "tester", "not allowed"); err != nil {
		t.Fatal(err)
	}

	waitFor(t, 15*time.Second, func() bool {
		v, _ := h.panel.Job(id)
		return v.Status == api.StatusSucceeded || v.Status == api.StatusFailed
	})
	view, _ := h.panel.Job(id)
	if view.Status != api.StatusFailed || !strings.Contains(view.Error, "approval rejected") {
		t.Fatalf("job view: %+v", view)
	}
	hasDryRun, hasApprovalFailed, hasExecute := false, false, false
	for _, e := range view.Stages {
		if e.Stage == api.StageDryRun && e.Status == api.EventSucceeded {
			hasDryRun = true
		}
		if e.Stage == api.StageApproval && e.Status == api.EventFailed {
			hasApprovalFailed = true
		}
		if e.Stage == api.StageExecute {
			hasExecute = true
		}
	}
	if !hasDryRun || !hasApprovalFailed || hasExecute {
		t.Fatalf("unexpected stages: %+v", view.Stages)
	}
}

func TestDeployOnlyAgentDoesNotClaimOpsJobs(t *testing.T) {
	h := newHarness(t) // 默认 roles=[deploy]
	_, _ = start(t, h, poller.Options{})
	waitFor(t, 15*time.Second, func() bool { return len(h.panel.Nodes()) == 1 })

	id, err := h.panel.CreateOpsJob(api.OpsTask{Mode: api.OpsModeLLM, Description: "查看磁盘"})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
	view, _ := h.panel.Job(id)
	if view.Status != mockpanel.StatusPending {
		t.Fatalf("deploy-only agent should not claim ops job: %+v", view)
	}
}
