package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/geelato/deploy-agent/internal/deploy/config"
	"github.com/geelato/deploy-agent/internal/deploy/ops/safety"
)

// ============================================================
// OllamaClient 本地 LLM（Ollama）
// 用法：在内网部署 Ollama + qwen2.5-coder 模型，数据不出网。
// ============================================================

type OllamaClient struct {
	baseURL string
	model   string
	http    *http.Client
}

// NewOllamaClient 构造
func NewOllamaClient(cfg config.LocalLLMConfig, timeoutSec int) (*OllamaClient, error) {
	if cfg.BaseURL == "" || cfg.Model == "" {
		// 本地模型可选：未配置时返回 nil，调用方应判断
		return &OllamaClient{}, nil
	}
	return &OllamaClient{
		baseURL: cfg.BaseURL,
		model:   cfg.Model,
		http:    &http.Client{Timeout: time.Duration(timeoutSec) * time.Second},
	}, nil
}

// Call 调用 Ollama（/api/chat 接口，支持 tools）
func (c *OllamaClient) Call(ctx context.Context, desc string, tools []map[string]any) (*safety.Decision, error) {
	if c.baseURL == "" {
		return nil, fmt.Errorf("ollama not configured")
	}

	// Ollama 的 tools 字段格式与 OpenAI 类似但略有差异
	ollamaTools := convertToolsForOllama(tools)
	body := map[string]any{
		"model": c.model,
		"messages": []map[string]any{
			{"role": "system", "content": SystemPrompt},
			{"role": "user", "content": desc},
		},
		"tools":   ollamaTools,
		"stream":  false,
		"options": map[string]any{"temperature": 0.1},
	}
	jsonBody, _ := json.Marshal(body)

	req, _ := http.NewRequestWithContext(ctx, "POST", c.baseURL+"/api/chat", bytes.NewReader(jsonBody))
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("call ollama: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ollama http %d: %s", resp.StatusCode, string(raw))
	}
	return parseOllamaResponse(raw)
}

// convertToolsForOllama 把 OpenAI 格式转 Ollama 格式
// 主要差异：OpenAI 是 {type:function, function:{name, parameters}}，
// Ollama 直接是 {type:function, function:{name, description, parameters}}
func convertToolsForOllama(tools []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		fn, _ := t["function"].(map[string]any)
		if fn == nil {
			continue
		}
		out = append(out, map[string]any{
			"type":     "function",
			"function": fn,
		})
	}
	return out
}

// parseOllamaResponse 解析 Ollama 响应（/api/chat 返回的 JSON）
func parseOllamaResponse(body []byte) (*safety.Decision, error) {
	var resp struct {
		Message struct {
			Content   string `json:"content"`
			ToolCalls []struct {
				Function struct {
					Name      string         `json:"name"`
					Arguments map[string]any `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("parse ollama response: %w", err)
	}
	if len(resp.Message.ToolCalls) == 0 {
		return nil, fmt.Errorf("ollama returned no tool_call (content: %s)", resp.Message.Content)
	}
	tc := resp.Message.ToolCalls[0].Function
	return &safety.Decision{
		ToolName:  tc.Name,
		Params:    tc.Arguments,
		Reasoning: resp.Message.Content,
	}, nil
}
