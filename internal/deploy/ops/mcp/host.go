package mcp

import (
	"context"
	"log/slog"
	"sort"
	"sync"
)

// Host 工具注册表 + 调度器
type Host struct {
	mu    sync.RWMutex
	tools map[string]Tool
	log   *slog.Logger
}

// NewHost 创建空 Host
func NewHost(log *slog.Logger) *Host {
	if log == nil {
		log = slog.Default()
	}
	return &Host{
		tools: make(map[string]Tool),
		log:   log,
	}
}

// Register 注册一个工具（同名会覆盖）
func (h *Host) Register(t Tool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.tools[t.Name()] = t
	h.log.Info("tool registered", "name", t.Name(), "risk", t.RiskLevel())
}

// Get 取工具
func (h *Host) Get(name string) (Tool, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	t, ok := h.tools[name]
	if !ok {
		return nil, ErrToolNotFound
	}
	return t, nil
}

// Names 已注册的工具名（排序后返回，便于稳定输出）
func (h *Host) Names() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]string, 0, len(h.tools))
	for name := range h.tools {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// ListForLLM 返回 LLM 可见的工具清单（转 OpenAI function-calling 格式）
func (h *Host) ListForLLM() []map[string]any {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]map[string]any, 0, len(h.tools))
	for _, t := range h.tools {
		out = append(out, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        t.Name(),
				"description": t.Description(),
				"parameters":  t.InputSchema(),
			},
			// 非标字段，给 LLM 决策时参考（部分模型会忽略）
			"risk_level": string(t.RiskLevel()),
		})
	}
	return out
}

// Execute 调用工具（注意：这里只做调用，安全校验由 safety.Pipeline 在外层完成）
func (h *Host) Execute(ctx context.Context, name string, params map[string]any) (*ToolResult, error) {
	t, err := h.Get(name)
	if err != nil {
		return nil, err
	}
	return t.Execute(ctx, params)
}
