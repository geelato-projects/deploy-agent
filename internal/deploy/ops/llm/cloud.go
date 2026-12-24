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
// CloudClient 云端 LLM（OpenAI 兼容协议）
// 支持：DeepSeek / 通义千问（DashScope 兼容模式）/ OpenAI
// ============================================================

type CloudClient struct {
	provider string
	apiKey   string
	baseURL  string
	model    string
	http     *http.Client
}

// NewCloudClient 构造
func NewCloudClient(cfg config.CloudLLMConfig, timeoutSec int) (*CloudClient, error) {
	if cfg.BaseURL == "" || cfg.Model == "" {
		return nil, fmt.Errorf("cloud llm config incomplete")
	}
	return &CloudClient{
		provider: cfg.Provider,
		apiKey:   cfg.APIKey,
		baseURL:  cfg.BaseURL,
		model:    cfg.Model,
		http:     &http.Client{Timeout: time.Duration(timeoutSec) * time.Second},
	}, nil
}

// Call 调用云端 LLM
func (c *CloudClient) Call(ctx context.Context, desc string, tools []map[string]any) (*safety.Decision, error) {
	if c.apiKey == "" {
		return nil, fmt.Errorf("cloud llm api_key not configured")
	}

	// 构造 OpenAI 兼容请求
	body := map[string]any{
		"model": c.model,
		"messages": []map[string]any{
			{"role": "system", "content": SystemPrompt},
			{"role": "user", "content": desc},
		},
		"tools":       tools,
		"tool_choice": "auto",
		"temperature": 0.1, // 低温度 → 决策更稳定
	}
	jsonBody, _ := json.Marshal(body)

	url := c.baseURL + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(jsonBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("call cloud llm: %w", err)
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cloud llm http %d: %s", resp.StatusCode, string(raw))
	}
	return parseFunctionCall(raw)
}
