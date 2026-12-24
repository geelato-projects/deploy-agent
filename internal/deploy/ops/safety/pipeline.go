package safety

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/geelato/deploy-agent/internal/deploy/api"
	"github.com/geelato/deploy-agent/internal/deploy/ops/mcp"
	"github.com/geelato/deploy-agent/pkg/audit"
)

// ============================================================
// 接口定义（依赖倒置：pipeline 不绑定具体实现）
// ============================================================

// LLMCaller LLM 调用抽象（由 llm.Router 实现）
type LLMCaller interface {
	// Decide 让 LLM 根据任务描述和可用工具，决策调用哪个工具、生成什么参数
	Decide(ctx context.Context, desc string, tools []map[string]any) (*Decision, error)
}

// Decision LLM 的决策结果
type Decision struct {
	ToolName   string         `json:"tool_name"`
	Params     map[string]any `json:"params"`
	Reasoning  string         `json:"reasoning"`
	Confidence float64        `json:"confidence"`
}

// Approver 审批抽象（由面板 REST 客户端实现）
type Approver interface {
	Request(ctx context.Context, req *ApprovalRequest) (*ApprovalResult, error)
}

// ApprovalRequest 审批请求
type ApprovalRequest struct {
	TaskID        string
	AgentID       string
	ActionSummary string
	DryrunResult  string
	RiskLevel     string
	AffectedPaths []string
	Tool          string
	Params        map[string]any
}

// ApprovalResult 审批结果
type ApprovalResult struct {
	Approved bool
	Approver string
	Reason   string
}

// Auditor 审计器抽象（由 audit.Logger 实现）
type Auditor interface {
	Log(entry *audit.Entry)
}

// Reporter 阶段事件与日志上报
type Reporter interface {
	Event(stage, status, message string)
	Log(line string)
}

// ============================================================
// Pipeline
// ============================================================

// TaskInput 管线输入
type TaskInput struct {
	TaskID           string
	Description      string
	Parameters       []byte
	ModelRoutingHint string
	// Decision 非空时跳过 LLM 决策，直接使用该工具调用（仍经过完整安全校验与审批）
	Decision *Decision
}

// Outcome 管线输出
type Outcome struct {
	Status     string
	Summary    string
	Output     []byte
	Error      string
	AuditChain []*audit.Entry
}

// Pipeline 安全执行管线
type Pipeline struct {
	cfg      Config
	tools    *mcp.Host
	llm      LLMCaller
	approver Approver
	auditor  Auditor
	reporter Reporter
	log      *slog.Logger
	agentID  string
}

// NewPipeline 构造
func NewPipeline(cfg Config, tools *mcp.Host, auditor Auditor, agentID string, log *slog.Logger) *Pipeline {
	if log == nil {
		log = slog.Default()
	}
	return &Pipeline{
		cfg:     cfg,
		tools:   tools,
		auditor: auditor,
		log:     log,
		agentID: agentID,
	}
}

// SetLLM 注入 LLM 调用器
func (p *Pipeline) SetLLM(l LLMCaller) { p.llm = l }

// SetApprover 注入审批器
func (p *Pipeline) SetApprover(a Approver) { p.approver = a }

// SetReporter 注入事件与日志上报器
func (p *Pipeline) SetReporter(r Reporter) { p.reporter = r }

// Execute 执行一个任务的全流程
func (p *Pipeline) Execute(ctx context.Context, in *TaskInput) *Outcome {
	o := &Outcome{}
	chain := []*audit.Entry{}
	defer func() { o.AuditChain = chain }()
	mode := "llm"
	if in.Decision != nil {
		mode = "tool"
	}
	p.log.Debug("ops pipeline start", "task", in.TaskID, "agent", p.agentID, "mode", mode)

	// ── Step 1: 决策 / 校验工具与参数 ──
	p.event(api.StageValidate, api.EventStarted, "")
	decision := in.Decision
	if decision == nil {
		if p.llm == nil {
			p.event(api.StageValidate, api.EventFailed, "llm caller not configured")
			return p.fail(&chain, o, "llm caller not configured")
		}
		t0 := time.Now()
		var err error
		decision, err = p.llm.Decide(ctx, in.Description, p.tools.ListForLLM())
		p.recordAudit(&chain, &audit.Entry{
			Phase:      audit.PhaseLLMCall,
			Actor:      audit.ActorLLM,
			Action:     "decide_tool",
			Input:      []byte(in.Description),
			Output:     mustJSON(decision),
			DurationMs: int32(time.Since(t0).Milliseconds()),
			TaskID:     in.TaskID,
		})
		p.log.Debug("llm decide", "task", in.TaskID, "duration_ms", time.Since(t0).Milliseconds(), "ok", err == nil)
		if err != nil {
			p.event(api.StageValidate, api.EventFailed, "llm decide failed: "+err.Error())
			return p.fail(&chain, o, "llm decide failed: "+err.Error())
		}
	}
	if err := p.validateDecision(decision); err != nil {
		p.recordAudit(&chain, &audit.Entry{
			Phase:  audit.PhaseParamCheck,
			Actor:  audit.ActorAgent,
			Action: "param_check",
			Output: []byte(err.Error()),
			TaskID: in.TaskID,
		})
		p.event(api.StageValidate, api.EventFailed, err.Error())
		return p.fail(&chain, o, "param check failed: "+err.Error())
	}
	tool, err := p.tools.Get(decision.ToolName)
	if err != nil {
		p.event(api.StageValidate, api.EventFailed, err.Error())
		return p.fail(&chain, o, err.Error())
	}
	risk := string(tool.RiskLevel())
	p.log.Info("ops decision accepted", "task_id", in.TaskID, "tool", decision.ToolName, "risk", risk)
	p.log.Debug("ops tool selected", "task", in.TaskID, "tool", decision.ToolName, "risk", risk,
		"params_keys", len(decision.Params), "confidence", decision.Confidence)
	p.logMsg(fmt.Sprintf("tool=%s risk=%s params=%s", decision.ToolName, risk, string(mustJSON(decision.Params))))
	p.event(api.StageValidate, api.EventSucceeded, fmt.Sprintf("tool=%s risk=%s", decision.ToolName, risk))

	needsApproval := tool.RiskLevel().NeedsApproval() || p.cfg.NeedsApproval(risk)

	// ── Step 2: Dry-run（中高危：先给审批人/日志看预演结果） ──
	drySummary := ""
	if p.cfg.DryRunEnabled && (needsApproval || risk != "LOW") {
		p.event(api.StageDryRun, api.EventStarted, "")
		t := time.Now()
		params := copyMap(decision.Params)
		params["dry_run"] = true
		result, err := p.tools.Execute(ctx, decision.ToolName, params)
		p.recordAudit(&chain, &audit.Entry{
			Phase:      audit.PhaseDryRun,
			Actor:      audit.ActorAgent,
			Action:     "dry_run_" + decision.ToolName,
			Input:      mustJSON(params),
			Output:     mustJSON(result),
			DurationMs: int32(time.Since(t).Milliseconds()),
			TaskID:     in.TaskID,
		})
		if err != nil || result == nil || !result.Success {
			msg := "dry-run failed"
			if err != nil {
				msg += ": " + err.Error()
			} else if result != nil && result.Summary != "" {
				msg += ": " + result.Summary
			}
			p.event(api.StageDryRun, api.EventFailed, msg)
			return p.fail(&chain, o, msg)
		}
		drySummary = result.Summary
		p.log.Debug("ops dryrun ok", "task", in.TaskID, "tool", decision.ToolName,
			"duration_ms", time.Since(t).Milliseconds(), "summary", drySummary)
		p.event(api.StageDryRun, api.EventSucceeded, drySummary)
	}

	// ── Step 3: 高危 → 请求人工审批 ──
	if needsApproval {
		if p.approver == nil {
			return p.fail(&chain, o, "approver not configured for high-risk task")
		}
		p.event(api.StageApproval, api.EventStarted, "risk="+risk)
		p.log.Debug("ops approval requested", "task", in.TaskID, "tool", decision.ToolName, "risk", risk)
		req := &ApprovalRequest{
			TaskID:        in.TaskID,
			AgentID:       p.agentID,
			ActionSummary: summarizeAction(tool.Name(), decision.Params),
			DryrunResult:  drySummary,
			RiskLevel:     risk,
			AffectedPaths: extractPaths(decision.Params),
			Tool:          tool.Name(),
			Params:        decision.Params,
		}
		t1 := time.Now()
		resp, err := p.approver.Request(ctx, req)
		p.recordAudit(&chain, &audit.Entry{
			Phase:      audit.PhaseApproval,
			Actor:      audit.ActorHuman,
			Action:     "approve_or_reject",
			Input:      mustJSON(req),
			Output:     mustJSON(resp),
			DurationMs: int32(time.Since(t1).Milliseconds()),
			TaskID:     in.TaskID,
		})
		if err != nil {
			p.event(api.StageApproval, api.EventFailed, err.Error())
			return p.fail(&chain, o, "approval request failed: "+err.Error())
		}
		if resp == nil || !resp.Approved {
			msg := "approval rejected"
			if resp != nil && resp.Reason != "" {
				msg += ": " + resp.Reason
			}
			p.event(api.StageApproval, api.EventFailed, msg)
			return p.fail(&chain, o, msg)
		}
		p.log.Debug("ops approval result", "task", in.TaskID, "approved", resp != nil && resp.Approved,
			"duration_ms", time.Since(t1).Milliseconds())
		p.event(api.StageApproval, api.EventSucceeded, "approved by "+resp.Approver)
	}

	// ── Step 4: 真正执行 ──
	p.event(api.StageExecute, api.EventStarted, "")
	t2 := time.Now()
	result, err := p.tools.Execute(ctx, decision.ToolName, decision.Params)
	p.recordAudit(&chain, &audit.Entry{
		Phase:      audit.PhaseExecute,
		Actor:      audit.ActorTool,
		Action:     decision.ToolName,
		Input:      mustJSON(decision.Params),
		Output:     mustJSON(result),
		DurationMs: int32(time.Since(t2).Milliseconds()),
		TaskID:     in.TaskID,
	})
	p.log.Debug("ops tool execute", "task", in.TaskID, "tool", decision.ToolName,
		"duration_ms", time.Since(t2).Milliseconds(), "ok", err == nil && result != nil && result.Success)
	if err != nil {
		p.event(api.StageExecute, api.EventFailed, err.Error())
		return p.fail(&chain, o, err.Error())
	}
	if result == nil || !result.Success {
		msg := "tool reported failure"
		if result != nil && result.Summary != "" {
			msg = result.Summary
		}
		p.event(api.StageExecute, api.EventFailed, msg)
		return p.fail(&chain, o, msg)
	}

	p.event(api.StageExecute, api.EventSucceeded, result.Summary)
	o.Status = "SUCCESS"
	o.Summary = result.Summary
	o.Output = mustJSON(result.Data)
	return o
}

func (p *Pipeline) fail(chain *[]*audit.Entry, o *Outcome, msg string) *Outcome {
	o.Status = "FAILED"
	o.Error = msg
	return o
}

func (p *Pipeline) validateDecision(d *Decision) error {
	if d == nil {
		return fmt.Errorf("empty decision")
	}
	if d.ToolName == "" {
		return fmt.Errorf("llm returned empty tool name")
	}
	raw, _ := json.Marshal(d.Params)
	if p.cfg.ContainsBlockedPattern(string(raw)) {
		return fmt.Errorf("params contain blocked pattern")
	}
	if p.cfg.ContainsBlockedPattern(d.Reasoning) {
		return fmt.Errorf("reasoning contains blocked pattern")
	}
	return nil
}

func (p *Pipeline) recordAudit(chain *[]*audit.Entry, e *audit.Entry) {
	e.Timestamp = time.Now()
	e.AgentID = p.agentID
	if p.auditor != nil {
		p.auditor.Log(e)
	}
	*chain = append(*chain, e)
}

func (p *Pipeline) event(stage, status, message string) {
	if p.reporter != nil {
		p.reporter.Event(stage, status, message)
	}
}

func (p *Pipeline) logMsg(line string) {
	if p.reporter != nil {
		p.reporter.Log(line)
	}
}

// ============================================================
// 辅助
// ============================================================

func mustJSON(v any) []byte {
	if v == nil {
		return nil
	}
	b, _ := json.Marshal(v)
	return b
}

func copyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func summarizeAction(toolName string, params map[string]any) string {
	return fmt.Sprintf("tool=%s params=%s", toolName, string(mustJSON(params)))
}

func extractPaths(params map[string]any) []string {
	var paths []string
	for _, key := range []string{"path", "output_dir", "target"} {
		if v, ok := params[key].(string); ok {
			paths = append(paths, v)
		}
	}
	return paths
}
