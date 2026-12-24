// Package audit 定义审计日志的共享数据结构。
// 中心与 Agent 共用这套结构，便于日志格式一致与跨端流转。
package audit

import "time"

// Phase 审计阶段
type Phase string

const (
	PhaseLLMCall    Phase = "llm_call"    // LLM 决策调用
	PhaseDryRun     Phase = "dryrun"      // Dry-run 预演
	PhaseApproval   Phase = "approval"    // 人工审批
	PhaseExecute    Phase = "execute"     // 工具实际执行
	PhaseToolCall   Phase = "tool_call"   // 工具调用（execute 的细化）
	PhaseParamCheck Phase = "param_check" // 参数安全校验
)

// Actor 操作发起者
type Actor string

const (
	ActorLLM    Actor = "llm"
	ActorTool   Actor = "tool"
	ActorAgent  Actor = "agent"
	ActorHuman  Actor = "human"
	ActorSystem Actor = "system"
)

// Entry 单条审计记录（append-only）
type Entry struct {
	ID         int64     `json:"id" db:"id"`
	Timestamp  time.Time `json:"timestamp" db:"timestamp"`
	TaskID     string    `json:"task_id" db:"task_id"`
	AgentID    string    `json:"agent_id" db:"agent_id"`
	Phase      Phase     `json:"phase" db:"phase"`
	Actor      Actor     `json:"actor" db:"actor"`
	Action     string    `json:"action" db:"action"`
	Input      []byte    `json:"input,omitempty" db:"input"`
	Output     []byte    `json:"output,omitempty" db:"output"`
	DurationMs int32     `json:"duration_ms" db:"duration_ms"`
}

// NewEntry 快速构造
func NewEntry(phase Phase, actor Actor, action string) *Entry {
	return &Entry{
		Timestamp: time.Now(),
		Phase:     phase,
		Actor:     actor,
		Action:    action,
	}
}
