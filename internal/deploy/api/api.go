// Package api 定义部署 Agent 与控制面板之间的 JSON 契约。
//
// recipe 采用严格解码，白名单之外的字段一律拒绝；任何字段都不是 shell 字符串。
package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// 任务类型
const (
	TypeDeploy    = "deploy"
	TypeUninstall = "uninstall"
	TypeOps       = "ops"
)

// 运维任务模式
const (
	OpsModeLLM  = "llm"
	OpsModeTool = "tool"
)

// 运维任务阶段名
const (
	StageValidate = "validate"
	StageDryRun   = "dryrun"
	StageApproval = "approval"
	StageExecute  = "execute"
)

// 审批状态
const (
	ApprovalPending  = "pending"
	ApprovalApproved = "approved"
	ApprovalRejected = "rejected"
	ApprovalExpired  = "expired"
)

// 任务终态
const (
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
)

// 任务阶段名，同时是阶段事件的 stage 取值。前八个属于部署，后两个属于卸载。
const (
	StagePrecheck    = "precheck"
	StageDownload    = "download"
	StageUnpack      = "unpack"
	StageSwitch      = "switch"
	StageReload      = "reload"
	StageHealthcheck = "healthcheck"
	StageCleanup     = "cleanup"
	StageRollback    = "rollback"
	StageStop        = "stop"
	StageRemove      = "remove"
)

// 阶段事件状态
const (
	EventStarted   = "started"
	EventSucceeded = "succeeded"
	EventFailed    = "failed"
)

// recipe 取值
const (
	ExecutorHost   = "host"
	ExecutorDocker = "docker"

	StrategyProcess = "process"
	StrategySystemd = "systemd"

	RuntimeJava = "java"
	RuntimeNode = "node"
	RuntimeGo   = "go"

	HealthHTTP    = "http"
	HealthTCP     = "tcp"
	HealthSystemd = "systemd"
)

// RegisterRequest 首次注册请求，EnrollmentToken 只能使用一次
type RegisterRequest struct {
	EnrollmentToken string   `json:"enrollment_token"`
	Hostname        string   `json:"hostname"`
	Os              string   `json:"os"`
	Arch            string   `json:"arch"`
	AgentVersion    string   `json:"agent_version"`
	Roles           []string `json:"roles,omitempty"`
	Tags            []string `json:"tags,omitempty"`
}

// RegisterResponse 注册结果，Token 是之后的永久凭证
type RegisterResponse struct {
	AgentID              string `json:"agent_id"`
	Token                string `json:"token"`
	PanelPublicKey       string `json:"panel_public_key"`
	HeartbeatIntervalSec int    `json:"heartbeat_interval_sec"`
}

// Disk 单个挂载点的磁盘用量
type Disk struct {
	Mount       string  `json:"mount"`
	UsedPercent float64 `json:"used_percent"`
	TotalBytes  int64   `json:"total_bytes"`
	FreeBytes   int64   `json:"free_bytes"`
}

// Metrics 一次心跳携带的机器指标
type Metrics struct {
	CPUPercent float64 `json:"cpu_percent"`
	MemPercent float64 `json:"mem_percent"`
	Disks      []Disk  `json:"disks"`
	Load1      float64 `json:"load1"`
	UptimeSec  int64   `json:"uptime_sec"`
}

// HeartbeatRequest 心跳
type HeartbeatRequest struct {
	Ts            int64    `json:"ts"`
	Metrics       Metrics  `json:"metrics"`
	RunningJobID  string   `json:"running_job_id,omitempty"`
	RunningJobIDs []string `json:"running_job_ids,omitempty"`
	Roles         []string `json:"roles,omitempty"`
}

// HeartbeatResponse 心跳应答，面板可以借它调整心跳间隔
type HeartbeatResponse struct {
	HeartbeatIntervalSec int `json:"heartbeat_interval_sec"`
}

// Artifact 制品描述
type Artifact struct {
	ID          string `json:"id"`
	SHA256      string `json:"sha256"`
	Size        int64  `json:"size"`
	DownloadURL string `json:"download_url"`
}

// Recipe 部署说明书，字段全部在白名单内
type Recipe struct {
	Executor       string            `json:"executor"`
	Host           HostConfig        `json:"host"`
	Docker         DockerConfig      `json:"docker"`
	Env            map[string]string `json:"env,omitempty"`
	Healthcheck    Healthcheck       `json:"healthcheck"`
	EnvFiles       []string          `json:"env_files"`
	Precheck       Precheck          `json:"precheck"`
	RetainReleases int               `json:"retain_releases"`
}

// HostConfig 宿主执行器配置
type HostConfig struct {
	Strategy string `json:"strategy"`
	Unit     string `json:"unit"`
	Jar      string `json:"jar"`
	// Runtime process 策略的运行方式：空或 java（默认）、node、go
	Runtime string `json:"runtime,omitempty"`
	// Entry node 为入口脚本（如 server.js），go 为可执行文件名；runtime=node/go 时必填
	Entry string `json:"entry,omitempty"`
}

// EffectiveRuntime 返回 process 策略实际使用的运行方式；空值兼容旧任务的 java。
func (h HostConfig) EffectiveRuntime() string {
	if h.Runtime == "" {
		return RuntimeJava
	}
	return h.Runtime
}

// DockerConfig 容器执行器配置
type DockerConfig struct {
	ComposeFile string `json:"compose_file"`
}

// Healthcheck 健康检查配置
type Healthcheck struct {
	Type        string `json:"type"`
	Port        int    `json:"port"`
	Path        string `json:"path"`
	IntervalSec int    `json:"interval_sec"`
	Retries     int    `json:"retries"`
}

// Precheck 部署前置检查
type Precheck struct {
	MinFreeDiskMB int `json:"min_free_disk_mb"`
}

// OpsTask 运维任务内容。Mode 为 llm 时由 LLM 依据 Description 选择工具；
// Mode 为 tool 时执行显式指定的 Tool 与 Params，两者都必须通过安全管线。
type OpsTask struct {
	Mode             string         `json:"mode"`
	Description      string         `json:"description,omitempty"`
	Tool             string         `json:"tool,omitempty"`
	Params           map[string]any `json:"params,omitempty"`
	TimeoutSec       int            `json:"timeout_sec,omitempty"`
	ModelRoutingHint string         `json:"model_routing_hint,omitempty"`
}

// ApprovalRequest Agent 向面板提交的高危操作审批请求
type ApprovalRequest struct {
	TaskID        string         `json:"task_id,omitempty"`
	AgentID       string         `json:"agent_id,omitempty"`
	PlanHash      string         `json:"plan_hash"`
	Tool          string         `json:"tool"`
	Params        map[string]any `json:"params,omitempty"`
	RiskLevel     string         `json:"risk_level"`
	ActionSummary string         `json:"action_summary,omitempty"`
	DryrunResult  string         `json:"dryrun_result,omitempty"`
	AffectedPaths []string       `json:"affected_paths,omitempty"`
}

// ApprovalCreateResponse 创建审批请求的应答
type ApprovalCreateResponse struct {
	ApprovalID string `json:"approval_id"`
	Status     string `json:"status"`
}

// ApprovalStatusResponse 查询审批状态的应答
type ApprovalStatusResponse struct {
	ApprovalID string `json:"approval_id"`
	Status     string `json:"status"`
	Approver   string `json:"approver,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// Job 面板下发的任务（部署或运维）。
// 两类任务共用 ID/Attempt/Type/AgentID/Exp/Signature 信封字段；
// deploy 使用 App/Version/Artifact/Recipe，ops 使用 Ops。
// Signature 覆盖任务的全部字段，见 SigningPayload。
type Job struct {
	ID        string   `json:"id"`
	Attempt   int      `json:"attempt"`
	Type      string   `json:"type"`
	App       string   `json:"app,omitempty"`
	Version   string   `json:"version,omitempty"`
	AgentID   string   `json:"agent_id"`
	Artifact  Artifact `json:"artifact,omitempty"`
	Recipe    Recipe   `json:"recipe,omitempty"`
	Ops       *OpsTask `json:"ops,omitempty"`
	Exp       int64    `json:"exp"`
	Signature string   `json:"signature"`
}

// Event 阶段事件
type Event struct {
	Stage   string `json:"stage"`
	Status  string `json:"status"`
	At      int64  `json:"at"`
	Message string `json:"message"`
}

// RollbackInfo 回滚结果
type RollbackInfo struct {
	Performed bool   `json:"performed"`
	Version   string `json:"version"`
	Healthy   bool   `json:"healthy"`
}

// CompleteRequest 任务终态上报
type CompleteRequest struct {
	Status     string        `json:"status"`
	Summary    string        `json:"summary"`
	Error      string        `json:"error"`
	Rollback   *RollbackInfo `json:"rollback,omitempty"`
	StartedAt  int64         `json:"started_at"`
	FinishedAt int64         `json:"finished_at"`
}

var (
	namePattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	unitPattern   = regexp.MustCompile(`^geelato-app@[a-z0-9][a-z0-9._-]{0,63}$`)
	hexPattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
)

const (
	maxRecipeEnvEntries  = 128
	maxRecipeEnvValueLen = 4096
)

// ValidateName 校验会落到路径里的名称（应用、版本、任务 ID）
func ValidateName(s, what string) error {
	if !namePattern.MatchString(s) {
		return fmt.Errorf("invalid %s %q", what, s)
	}
	return nil
}

// DecodeJob 严格解码任务：未知字段与非法取值都报错。
// 正式任务要求 artifact.download_url 为完整 http(s) URL。
func DecodeJob(data []byte) (*Job, error) {
	return decodeJob(data, false)
}

// DecodeDebugJob 严格解码调试模式任务：字段校验与正式任务一致，
// 仅允许 artifact.download_url 使用本地路径 / file:// / 相对任务目录路径。
func DecodeDebugJob(data []byte) (*Job, error) {
	return decodeJob(data, true)
}

func decodeJob(data []byte, allowLocalDownloadURL bool) (*Job, error) {
	var j Job
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&j); err != nil {
		return nil, fmt.Errorf("decode job: %w", err)
	}
	if err := j.validate(allowLocalDownloadURL); err != nil {
		return nil, err
	}
	return &j, nil
}

// DecodeRecipe 严格解码 recipe 文件：未知字段与非法取值都报错
func DecodeRecipe(data []byte) (*Recipe, error) {
	var r Recipe
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("decode recipe: %w", err)
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return &r, nil
}

// Validate 校验正式面板任务并补全默认值
func (j *Job) Validate() error {
	return j.validate(false)
}

func (j *Job) validate(allowLocalDownloadURL bool) error {
	if err := ValidateName(j.ID, "job id"); err != nil {
		return err
	}
	if j.AgentID == "" {
		return errors.New("agent_id is required")
	}
	switch j.Type {
	case TypeDeploy:
		if j.Ops != nil {
			return errors.New("deploy job must not contain ops")
		}
		if err := ValidateName(j.App, "app"); err != nil {
			return err
		}
		if err := ValidateName(j.Version, "version"); err != nil {
			return err
		}
		if !hexPattern.MatchString(j.Artifact.SHA256) {
			return fmt.Errorf("invalid artifact sha256 %q", j.Artifact.SHA256)
		}
		if j.Artifact.ID == "" || j.Artifact.DownloadURL == "" {
			return errors.New("artifact id and download_url are required")
		}
		if !allowLocalDownloadURL {
			if err := validateDownloadURL(j.Artifact.DownloadURL); err != nil {
				return err
			}
		}
		return j.Recipe.Validate()
	case TypeUninstall:
		if j.Ops != nil {
			return errors.New("uninstall job must not contain ops")
		}
		if err := ValidateName(j.App, "app"); err != nil {
			return err
		}
		return j.Recipe.ValidateUninstall()
	case TypeOps:
		if j.App != "" || j.Version != "" || j.Artifact.ID != "" || j.Recipe.Executor != "" {
			return errors.New("ops job must not contain deploy fields")
		}
		if j.Ops == nil {
			return errors.New("ops job requires ops payload")
		}
		return j.Ops.Validate()
	default:
		return fmt.Errorf("unsupported job type %q", j.Type)
	}
}

// Validate 校验运维任务
func (o *OpsTask) Validate() error {
	switch o.Mode {
	case OpsModeLLM:
		if strings.TrimSpace(o.Description) == "" {
			return errors.New("ops.description is required in llm mode")
		}
		if len(o.Description) > 4000 {
			return errors.New("ops.description is too long")
		}
		if o.Tool != "" || len(o.Params) > 0 {
			return errors.New("ops.tool and ops.params are only allowed in tool mode")
		}
	case OpsModeTool:
		if o.Tool == "" || len(o.Tool) > 64 {
			return errors.New("ops.tool is required in tool mode")
		}
		if err := ValidateName(o.Tool, "ops.tool"); err != nil {
			return err
		}
		if o.Description != "" {
			return errors.New("ops.description is only allowed in llm mode")
		}
		raw, err := json.Marshal(o.Params)
		if err != nil {
			return fmt.Errorf("ops.params: %w", err)
		}
		if len(raw) > 16<<10 {
			return errors.New("ops.params is too large")
		}
	default:
		return fmt.Errorf("invalid ops.mode %q", o.Mode)
	}
	if o.TimeoutSec < 0 || o.TimeoutSec > 3600 {
		return fmt.Errorf("invalid ops.timeout_sec %d", o.TimeoutSec)
	}
	if len(o.ModelRoutingHint) > 64 {
		return errors.New("ops.model_routing_hint is too long")
	}
	return nil
}

// Validate 校验 recipe 并补全默认值。签名覆盖的是补全之后的内容。
func (r *Recipe) Validate() error {
	switch r.Executor {
	case ExecutorHost:
		switch r.Host.Strategy {
		case StrategySystemd:
			if !unitPattern.MatchString(r.Host.Unit) {
				return fmt.Errorf("invalid host.unit %q", r.Host.Unit)
			}
			if r.Host.Runtime != "" || r.Host.Entry != "" {
				return errors.New("host.runtime and host.entry are only allowed with host.strategy=process")
			}
		case StrategyProcess:
			switch r.Host.EffectiveRuntime() {
			case RuntimeJava:
				if r.Host.Entry != "" {
					return fmt.Errorf("invalid host.entry %q: only allowed with node/go runtime", r.Host.Entry)
				}
				if r.Host.Jar == "" {
					r.Host.Jar = "app.jar"
				}
				if err := validateFileName(r.Host.Jar, "host.jar"); err != nil {
					return err
				}
			case RuntimeNode, RuntimeGo:
				if r.Host.Jar != "" {
					return fmt.Errorf("host.jar is only allowed with java runtime, got %q", r.Host.Jar)
				}
				if r.Host.Entry == "" {
					return fmt.Errorf("host.entry is required for %s runtime", r.Host.Runtime)
				}
				if err := validateFileName(r.Host.Entry, "host.entry"); err != nil {
					return err
				}
			default:
				return fmt.Errorf("invalid host.runtime %q", r.Host.Runtime)
			}
		default:
			return fmt.Errorf("invalid host.strategy %q", r.Host.Strategy)
		}
	case ExecutorDocker:
		if err := validateFileName(r.Docker.ComposeFile, "docker.compose_file"); err != nil {
			return err
		}
	default:
		return fmt.Errorf("invalid executor %q", r.Executor)
	}

	if err := r.validateEnv(); err != nil {
		return err
	}

	switch r.Healthcheck.Type {
	case HealthHTTP, HealthTCP:
		if r.Healthcheck.Port < 1 || r.Healthcheck.Port > 65535 {
			return fmt.Errorf("invalid healthcheck.port %d", r.Healthcheck.Port)
		}
		if r.Healthcheck.Type == HealthHTTP {
			if r.Healthcheck.Path == "" {
				r.Healthcheck.Path = "/actuator/health"
			}
			if !strings.HasPrefix(r.Healthcheck.Path, "/") {
				return fmt.Errorf("invalid healthcheck.path %q", r.Healthcheck.Path)
			}
		}
	case HealthSystemd:
		if r.Host.Unit == "" {
			return errors.New("healthcheck type systemd requires host.unit")
		}
	default:
		return fmt.Errorf("invalid healthcheck.type %q", r.Healthcheck.Type)
	}
	if r.Healthcheck.IntervalSec == 0 {
		r.Healthcheck.IntervalSec = 5
	}
	if r.Healthcheck.IntervalSec < 1 || r.Healthcheck.IntervalSec > 60 {
		return fmt.Errorf("invalid healthcheck.interval_sec %d", r.Healthcheck.IntervalSec)
	}
	if r.Healthcheck.Retries == 0 {
		r.Healthcheck.Retries = 12
	}
	if r.Healthcheck.Retries < 1 || r.Healthcheck.Retries > 120 {
		return fmt.Errorf("invalid healthcheck.retries %d", r.Healthcheck.Retries)
	}

	for _, f := range r.EnvFiles {
		if !filepath.IsAbs(f) || strings.Contains(f, "..") {
			return fmt.Errorf("invalid env_files entry %q", f)
		}
	}
	if r.Precheck.MinFreeDiskMB < 0 {
		return fmt.Errorf("invalid precheck.min_free_disk_mb %d", r.Precheck.MinFreeDiskMB)
	}
	if r.Precheck.MinFreeDiskMB == 0 {
		r.Precheck.MinFreeDiskMB = 1024
	}
	if r.RetainReleases == 0 {
		r.RetainReleases = 5
	}
	if r.RetainReleases < 1 || r.RetainReleases > 50 {
		return fmt.Errorf("invalid retain_releases %d", r.RetainReleases)
	}
	return nil
}

func (r *Recipe) validateEnv() error {
	if len(r.Env) == 0 {
		return nil
	}
	allowed := (r.Executor == ExecutorHost && r.Host.Strategy == StrategyProcess) || r.Executor == ExecutorDocker
	if !allowed {
		return errors.New("recipe.env is only allowed with host.strategy=process or executor=docker")
	}
	if len(r.Env) > maxRecipeEnvEntries {
		return fmt.Errorf("recipe.env has too many entries: %d > %d", len(r.Env), maxRecipeEnvEntries)
	}
	for key, value := range r.Env {
		if !envKeyPattern.MatchString(key) {
			return fmt.Errorf("invalid recipe.env key %q", key)
		}
		if len(value) > maxRecipeEnvValueLen {
			return fmt.Errorf("recipe.env value for %q is too long: %d > %d", key, len(value), maxRecipeEnvValueLen)
		}
		if strings.ContainsRune(value, '\x00') {
			return fmt.Errorf("recipe.env value for %q contains NUL", key)
		}
	}
	return nil
}

// ValidateUninstall 校验卸载任务的 recipe：只需要知道怎么把应用停下来。
// 与 Validate 不同，它不补任何默认值——卸载任务的签名 canonical 就是面板发来的原样字段。
func (r *Recipe) ValidateUninstall() error {
	if len(r.Env) > 0 {
		return errors.New("recipe.env is not allowed for uninstall")
	}
	switch r.Executor {
	case ExecutorHost:
		switch r.Host.Strategy {
		case StrategyProcess:
			switch r.Host.EffectiveRuntime() {
			case RuntimeJava:
				if r.Host.Entry != "" {
					return fmt.Errorf("invalid host.entry %q: only allowed with node/go runtime", r.Host.Entry)
				}
			case RuntimeNode, RuntimeGo:
				if r.Host.Entry == "" {
					return fmt.Errorf("host.entry is required for %s runtime", r.Host.Runtime)
				}
				if err := validateFileName(r.Host.Entry, "host.entry"); err != nil {
					return err
				}
			default:
				return fmt.Errorf("invalid host.runtime %q", r.Host.Runtime)
			}
		case StrategySystemd:
			if !unitPattern.MatchString(r.Host.Unit) {
				return fmt.Errorf("invalid host.unit %q", r.Host.Unit)
			}
		default:
			return fmt.Errorf("invalid host.strategy %q", r.Host.Strategy)
		}
	case ExecutorDocker:
		if err := validateFileName(r.Docker.ComposeFile, "docker.compose_file"); err != nil {
			return err
		}
	default:
		return fmt.Errorf("invalid executor %q", r.Executor)
	}
	return nil
}

// SigningPayload 签名所覆盖的内容：任务里除签名外的每一个字段。
// deploy 任务保持原有格式；ops 任务把 ops 的 JSON 摘要计入签名。
func (j *Job) SigningPayload() []byte {
	if j.Type == TypeOps {
		opsJSON, _ := json.Marshal(j.Ops)
		sum := sha256.Sum256(opsJSON)
		return []byte(strings.Join([]string{
			j.ID, strconv.Itoa(j.Attempt), j.Type, j.AgentID,
			hex.EncodeToString(sum[:]), strconv.FormatInt(j.Exp, 10),
		}, "|"))
	}
	recipe, _ := json.Marshal(j.Recipe)
	sum := sha256.Sum256(recipe)
	return []byte(strings.Join([]string{
		j.ID, strconv.Itoa(j.Attempt), j.Type, j.App, j.Version, j.AgentID,
		j.Artifact.ID, j.Artifact.SHA256, strconv.FormatInt(j.Artifact.Size, 10), j.Artifact.DownloadURL,
		hex.EncodeToString(sum[:]), strconv.FormatInt(j.Exp, 10),
	}, "|"))
}

func validateDownloadURL(raw string) error {
	invalid := func() error {
		return fmt.Errorf("invalid artifact.download_url %q: must be an absolute http(s) URL", raw)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return invalid()
	}
	scheme := strings.ToLower(u.Scheme)
	if u.Host == "" || (scheme != "http" && scheme != "https") {
		return invalid()
	}
	return nil
}

func validateFileName(s, what string) error {
	if s == "" || s == "." || s == ".." || strings.ContainsAny(s, `/\`) || strings.ContainsRune(s, ':') {
		return fmt.Errorf("invalid %s %q: must be a plain file name", what, s)
	}
	return ValidateName(s, what)
}
