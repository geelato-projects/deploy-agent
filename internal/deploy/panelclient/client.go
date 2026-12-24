// Package panelclient 是部署 Agent 访问控制面板的 HTTP 客户端。所有请求都由 Agent 主动发起。
package panelclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/geelato/deploy-agent/internal/deploy/api"
)

// ErrUnauthorized 面板不认可当前令牌，需要重新注册
var ErrUnauthorized = errors.New("panel rejected the agent token")

// maxBody 非下载响应的读取上限
const maxBody = 4 << 20

// Error 面板返回了非 2xx
type Error struct {
	Method string
	Path   string
	Status int
	Body   string
}

func (e *Error) Error() string {
	return fmt.Sprintf("panel %s %s: %d %s", e.Method, e.Path, e.Status, e.Body)
}

// Client 面板客户端
type Client struct {
	base  *url.URL
	token string
	http  *http.Client
	log   *slog.Logger
}

// New 创建客户端。token 为空时请求不带凭证，只能调用注册接口。
func New(baseURL, token string, log *slog.Logger) (*Client, error) {
	if log == nil {
		log = slog.Default()
	}
	base, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil || base.Scheme == "" || base.Host == "" {
		return nil, fmt.Errorf("invalid panel url %q", baseURL)
	}
	return &Client{base: base, token: token, http: &http.Client{}, log: log}, nil
}

// WithToken 返回使用指定令牌的副本
func (c *Client) WithToken(token string) *Client {
	cp := *c
	cp.token = token
	return &cp
}

// Register 首次注册
func (c *Client) Register(ctx context.Context, req *api.RegisterRequest) (*api.RegisterResponse, error) {
	var out api.RegisterResponse
	err := c.do(ctx, http.MethodPost, "/api/agent/v1/register", req, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// Heartbeat 上报心跳
func (c *Client) Heartbeat(ctx context.Context, req *api.HeartbeatRequest) (*api.HeartbeatResponse, error) {
	var out api.HeartbeatResponse
	if err := c.do(ctx, http.MethodPost, "/api/agent/v1/heartbeat", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Claim 长轮询领任务：面板最多挂起 wait，期间有任务立即返回；没有任务时返回 nil。
func (c *Client) Claim(ctx context.Context, wait time.Duration) (*api.Job, error) {
	job, _, err := c.ClaimWithRaw(ctx, wait)
	return job, err
}

// ClaimWithRaw 同 Claim，同时返回面板下发的任务协议原始 JSON（用于保存 job.json）。
func (c *Client) ClaimWithRaw(ctx context.Context, wait time.Duration) (*api.Job, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, wait+15*time.Second)
	defer cancel()

	var raw json.RawMessage
	err := c.do(ctx, http.MethodPost, "/api/agent/v1/jobs/claim?wait="+fmt.Sprint(int(wait.Seconds())), nil, &raw)
	if err != nil || raw == nil {
		return nil, nil, err
	}
	job, err := api.DecodeJob(raw)
	if err != nil {
		return nil, nil, err
	}
	return job, append([]byte(nil), raw...), nil
}

// RenewLease 续租
func (c *Client) RenewLease(ctx context.Context, jobID string) error {
	return c.do(ctx, http.MethodPost, jobPath(jobID, "lease"), nil, nil)
}

// Event 上报阶段事件
func (c *Client) Event(ctx context.Context, jobID string, e api.Event) error {
	return c.do(ctx, http.MethodPost, jobPath(jobID, "events"), e, nil)
}

// Logs 上报日志
func (c *Client) Logs(ctx context.Context, jobID string, lines []string) error {
	return c.do(ctx, http.MethodPost, jobPath(jobID, "logs"), map[string][]string{"lines": lines}, nil)
}

// Complete 上报任务终态
func (c *Client) Complete(ctx context.Context, jobID string, r *api.CompleteRequest) error {
	return c.do(ctx, http.MethodPost, jobPath(jobID, "complete"), r, nil)
}

// CreateApproval 提交高危操作审批请求
func (c *Client) CreateApproval(ctx context.Context, jobID string, req *api.ApprovalRequest) (*api.ApprovalCreateResponse, error) {
	var out api.ApprovalCreateResponse
	if err := c.do(ctx, http.MethodPost, jobPath(jobID, "approvals"), req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetApproval 查询审批状态
func (c *Client) GetApproval(ctx context.Context, jobID, approvalID string) (*api.ApprovalStatusResponse, error) {
	var out api.ApprovalStatusResponse
	path := jobPath(jobID, "approvals/"+url.PathEscape(approvalID))
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Download 打开制品下载流，调用方负责关闭。
// 任务协议要求 artifact.download_url 为完整 http(s) URL，直接按其请求，不再拼接面板 base URL。
func (c *Client) Download(ctx context.Context, job *api.Job) (io.ReadCloser, error) {
	u := job.Artifact.DownloadURL
	if u == "" {
		return nil, errors.New("artifact download_url is empty")
	}
	start := time.Now()
	c.log.Debug("panel artifact download start", "job", job.ID, "artifact", job.Artifact.ID, "attempt", job.Attempt)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Debug("panel artifact download failed", "job", job.ID, "artifact", job.Artifact.ID,
			"duration_ms", time.Since(start).Milliseconds(), "err", err)
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		c.log.Debug("panel artifact download rejected", "job", job.ID, "artifact", job.Artifact.ID,
			"status", resp.StatusCode, "duration_ms", time.Since(start).Milliseconds())
		return nil, fmt.Errorf("download %s: %d %s", job.Artifact.ID, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	c.log.Debug("panel artifact download ready", "job", job.ID, "artifact", job.Artifact.ID,
		"status", resp.StatusCode, "duration_ms", time.Since(start).Milliseconds())
	return resp.Body, nil
}

func jobPath(jobID, suffix string) string {
	return "/api/agent/v1/jobs/" + url.PathEscape(jobID) + "/" + suffix
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	start := time.Now()
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base.String()+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Debug("panel request failed", "method", method, "path", path,
			"duration_ms", time.Since(start).Milliseconds(), "err", err)
		return err
	}
	defer resp.Body.Close()

	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	c.log.Debug("panel request", "method", method, "path", path, "status", resp.StatusCode,
		"duration_ms", time.Since(start).Milliseconds(), "response_bytes", len(data))
	text := strings.TrimSpace(string(data))
	switch {
	case resp.StatusCode == http.StatusNoContent:
		return nil
	case resp.StatusCode == http.StatusUnauthorized:
		return fmt.Errorf("%w: %s", ErrUnauthorized, text)
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return &Error{Method: method, Path: path, Status: resp.StatusCode, Body: text}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}
