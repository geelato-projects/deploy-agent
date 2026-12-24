// Package llm 实现 Edge Agent 的 LLM 调用与混合路由。
//
// 路由策略（Router.mode = "auto"）：
//   - 描述含敏感关键词（password/secret/生产库/内部）→ 走本地 Ollama（数据不出网）
//   - 否则 → 走云端 API（决策能力强、成本低）
//
// Router 实现 safety.LLMCaller 接口，被 Pipeline 直接调用。
package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/geelato/deploy-agent/internal/deploy/config"
	"github.com/geelato/deploy-agent/internal/deploy/ops/safety"
)

// Client LLM 客户端抽象
type Client interface {
	// Call 让 LLM 根据描述和工具清单，决策出一个工具调用
	Call(ctx context.Context, desc string, tools []map[string]any) (*safety.Decision, error)
}

// Router 混合路由器
type Router struct {
	mode    string // auto | cloud | local
	cloud   *CloudClient
	local   *OllamaClient
	timeout int
	log     *slog.Logger
}

// NewRouter 构造路由器。未配置的提供方延迟到实际调用时再报错，方便只用 tool 模式或只配一种模型
func NewRouter(cfg *config.LLMConfig) (*Router, error) {
	return NewRouterWithLogger(cfg, nil)
}

// NewRouterWithLogger 构造带调试日志的路由器
func NewRouterWithLogger(cfg *config.LLMConfig, log *slog.Logger) (*Router, error) {
	var cloud *CloudClient
	if cfg.Cloud.BaseURL != "" && cfg.Cloud.Model != "" {
		c, err := NewCloudClient(cfg.Cloud, cfg.TimeoutSec)
		if err != nil {
			return nil, fmt.Errorf("init cloud llm: %w", err)
		}
		cloud = c
	}
	local, err := NewOllamaClient(cfg.Local, cfg.TimeoutSec)
	if err != nil {
		return nil, fmt.Errorf("init local llm: %w", err)
	}
	return &Router{
		mode:    cfg.Router,
		cloud:   cloud,
		local:   local,
		timeout: cfg.TimeoutSec,
		log:     log,
	}, nil
}

// Decide 实现 safety.LLMCaller
func (r *Router) Decide(ctx context.Context, desc string, tools []map[string]any) (*safety.Decision, error) {
	client, provider, err := r.pick(desc)
	if err != nil {
		if r.log != nil {
			r.log.Debug("llm route failed", "mode", r.mode, "err", err)
		}
		return nil, err
	}
	start := time.Now()
	if r.log != nil {
		r.log.Debug("llm call start", "provider", provider, "mode", r.mode, "tools", len(tools),
			"description_length", len(desc))
	}
	decision, err := client.Call(ctx, desc, tools)
	if r.log != nil {
		ok := err == nil && decision != nil
		attrs := []any{"provider", provider, "mode", r.mode, "duration_ms", time.Since(start).Milliseconds(), "ok", ok}
		if decision != nil {
			attrs = append(attrs, "tool", decision.ToolName)
		}
		if err != nil {
			attrs = append(attrs, "err", err)
		}
		r.log.Debug("llm call finish", attrs...)
	}
	return decision, err
}

// pick 根据策略选模型
func (r *Router) pick(desc string) (Client, string, error) {
	switch r.mode {
	case "cloud":
		if r.cloud == nil {
			return nil, "cloud", fmt.Errorf("cloud llm is not configured")
		}
		return r.cloud, "cloud", nil
	case "local":
		if r.local == nil || r.local.baseURL == "" {
			return nil, "local", fmt.Errorf("local llm (ollama) is not configured")
		}
		return r.local, "local", nil
	case "auto", "":
		if containsSensitive(desc) {
			if r.local == nil || r.local.baseURL == "" {
				return nil, "local", fmt.Errorf("sensitive task requires local llm (ollama) but it is not configured")
			}
			return r.local, "local", nil
		}
		if r.cloud == nil {
			return nil, "cloud", fmt.Errorf("cloud llm is not configured")
		}
		return r.cloud, "cloud", nil
	}
	return nil, "", fmt.Errorf("unknown router mode %q", r.mode)
}

// containsSensitive 描述是否含敏感关键词（→ 走本地）
//
// 这是非常粗的策略；生产环境应基于服务器 sensitivity 标签 + 任务标签组合判断。
func containsSensitive(desc string) bool {
	low := strings.ToLower(desc)
	keywords := []string{
		"password", "secret", "private key", "token",
		"生产库", "核心数据库", "机密", "敏感",
	}
	for _, kw := range keywords {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

// ============================================================
// 通用辅助：解析 OpenAI 兼容的 function-calling 响应
// ============================================================

// parseFunctionCall 从 OpenAI 兼容响应里解析出第一个 tool_call
func parseFunctionCall(body []byte) (*safety.Decision, error) {
	var resp struct {
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("parse llm response: %w", err)
	}
	if len(resp.Choices) == 0 {
		return nil, fmt.Errorf("empty choices in llm response")
	}
	choice := resp.Choices[0].Message
	if len(choice.ToolCalls) == 0 {
		return nil, fmt.Errorf("llm returned no tool_call (content: %s)", choice.Content)
	}
	tc := choice.ToolCalls[0].Function
	var params map[string]any
	if tc.Arguments != "" {
		if err := json.Unmarshal([]byte(tc.Arguments), &params); err != nil {
			return nil, fmt.Errorf("parse tool args: %w", err)
		}
	}
	return &safety.Decision{
		ToolName:  tc.Name,
		Params:    params,
		Reasoning: choice.Content,
	}, nil
}
