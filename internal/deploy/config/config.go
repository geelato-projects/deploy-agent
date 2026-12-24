// Package config 加载 Agent 配置：先读 yaml，再补默认值，最后用环境变量覆盖。
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// Agent 角色
const (
	RoleDeploy = "deploy"
	RoleOps    = "ops"
)

// Config 配置根
type Config struct {
	Panel   PanelConfig   `yaml:"panel"`
	Paths   PathsConfig   `yaml:"paths"`
	Agent   AgentConfig   `yaml:"agent"`
	Runtime RuntimeConfig `yaml:"runtime"`
	Ops     OpsConfig     `yaml:"ops"`
	Logging LoggingConfig `yaml:"logging"`
}

// AgentConfig Agent 自身属性
type AgentConfig struct {
	// Roles 职责列表：deploy（部署）、ops（运维）。默认 [deploy]
	Roles []string `yaml:"roles"`
}

// OpsConfig 运维角色配置
type OpsConfig struct {
	// MaxConcurrent 同时执行的运维任务数
	MaxConcurrent int `yaml:"max_concurrent"`
	// ApprovalTimeoutSec 高危操作等待人工审批的最长秒数
	ApprovalTimeoutSec int `yaml:"approval_timeout_sec"`
	// PollIntervalSec 轮询审批状态的间隔秒数
	PollIntervalSec int          `yaml:"poll_interval_sec"`
	Safety          SafetyConfig `yaml:"safety"`
	LLM             LLMConfig    `yaml:"llm"`
}

// SafetyConfig 运维安全管线配置
type SafetyConfig struct {
	DryRunEnabled      bool     `yaml:"dry_run_enabled"`
	WhitelistPaths     []string `yaml:"whitelist_paths"`
	BlockedPatterns    []string `yaml:"blocked_patterns"`
	ApprovalRiskLevels []string `yaml:"approval_risk_levels"`
	SandboxDir         string   `yaml:"sandbox_dir"`
	// AllowedServices service_restart 工具允许操作的服务名白名单
	AllowedServices []string `yaml:"allowed_services"`
}

// LLMConfig LLM 路由配置（混合模式）
type LLMConfig struct {
	Router     string         `yaml:"router"` // auto | cloud | local
	Cloud      CloudLLMConfig `yaml:"cloud"`
	Local      LocalLLMConfig `yaml:"local"`
	TimeoutSec int            `yaml:"timeout_sec"`
}

// CloudLLMConfig 云端模型（OpenAI 兼容协议：DeepSeek/通义/OpenAI）
type CloudLLMConfig struct {
	Provider string `yaml:"provider"`
	APIKey   string `yaml:"api_key"`
	BaseURL  string `yaml:"base_url"`
	Model    string `yaml:"model"`
}

// LocalLLMConfig 本地模型（Ollama）
type LocalLLMConfig struct {
	BaseURL string `yaml:"base_url"`
	Model   string `yaml:"model"`
}

// PanelConfig 控制面板地址与首次注册用的一次性令牌
type PanelConfig struct {
	URL             string `yaml:"url"`
	EnrollmentToken string `yaml:"enrollment_token"`
}

// PathsConfig 本机目录
type PathsConfig struct {
	DataDir    string `yaml:"data_dir"`
	AppsRoot   string `yaml:"apps_root"`
	SecretsDir string `yaml:"secrets_dir"`
}

// RuntimeConfig 运行参数，时间单位都是秒
type RuntimeConfig struct {
	Tags                 []string `yaml:"tags"`
	HeartbeatIntervalSec int      `yaml:"heartbeat_interval_sec"`
	ClaimHoldSec         int      `yaml:"claim_hold_sec"`
	LeaseTTLSec          int      `yaml:"lease_ttl_sec"`
	LeaseRenewSec        int      `yaml:"lease_renew_sec"`
	JobTimeoutSec        int      `yaml:"job_timeout_sec"`
	JavaBin              string   `yaml:"java_bin"`
}

// LoggingConfig 日志配置
type LoggingConfig struct {
	Level string `yaml:"level"`
	// File 日志文件路径；为空时输出到 stdout（systemd/容器由外部收集）
	File string `yaml:"file"`
	// MaxSizeMB 单个日志文件最大大小（MB），超过后轮转
	MaxSizeMB int `yaml:"max_size_mb"`
	// MaxBackups 保留的历史日志文件数量
	MaxBackups int `yaml:"max_backups"`
}

// Default 生产环境默认值
func Default() Config {
	return Config{
		Agent: AgentConfig{Roles: []string{RoleDeploy}},
		Paths: PathsConfig{
			DataDir:    "/var/lib/geelato-agent",
			AppsRoot:   "/opt/geelato/apps",
			SecretsDir: "/etc/geelato/secrets",
		},
		Runtime: RuntimeConfig{
			HeartbeatIntervalSec: 15,
			ClaimHoldSec:         25,
			LeaseTTLSec:          60,
			LeaseRenewSec:        30,
			JobTimeoutSec:        600,
			JavaBin:              "java",
		},
		Ops: OpsConfig{
			MaxConcurrent:      1,
			ApprovalTimeoutSec: 600,
			PollIntervalSec:    2,
			Safety: SafetyConfig{
				DryRunEnabled:      true,
				BlockedPatterns:    []string{"rm -rf", "mkfs", "shutdown"},
				ApprovalRiskLevels: []string{"HIGH", "CRITICAL"},
			},
			LLM: LLMConfig{
				Router:     "auto",
				TimeoutSec: 60,
			},
		},
		Logging: LoggingConfig{Level: "info", MaxSizeMB: 50, MaxBackups: 5},
	}
}

// Load 从 path 加载配置
func Load(path string) (*Config, error) {
	cfg := Default()
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	cfg.applyEnvOverrides()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) applyEnvOverrides() {
	if v := os.Getenv("GEELATO_DEPLOY_PANEL_URL"); v != "" {
		c.Panel.URL = v
	}
	if v := os.Getenv("GEELATO_DEPLOY_ENROLL_TOKEN"); v != "" {
		c.Panel.EnrollmentToken = v
	}
	if v := os.Getenv("GEELATO_DEPLOY_DATA_DIR"); v != "" {
		c.Paths.DataDir = v
	}
	if v := os.Getenv("GEELATO_DEPLOY_APPS_ROOT"); v != "" {
		c.Paths.AppsRoot = v
	}
	if v := os.Getenv("GEELATO_DEPLOY_SECRETS_DIR"); v != "" {
		c.Paths.SecretsDir = v
	}
	if v := os.Getenv("GEELATO_AGENT_ROLES"); v != "" {
		var roles []string
		for _, r := range strings.Split(v, ",") {
			if r = strings.ToLower(strings.TrimSpace(r)); r != "" {
				roles = append(roles, r)
			}
		}
		c.Agent.Roles = roles
	}
	if v := os.Getenv("GEELATO_AGENT_CLOUD_KEY"); v != "" {
		c.Ops.LLM.Cloud.APIKey = v
	}
	if v := os.Getenv("GEELATO_DEPLOY_LOG_LEVEL"); v != "" {
		c.Logging.Level = v
	}
	if v := os.Getenv("GEELATO_DEPLOY_LOG_FILE"); v != "" {
		c.Logging.File = v
	}
}

// Validate 检查必填项与取值范围
func (c *Config) Validate() error {
	c.Panel.URL = strings.TrimRight(c.Panel.URL, "/")
	if !strings.Contains(c.Panel.URL, "://") {
		return errors.New("panel.url is required")
	}
	if c.Paths.DataDir == "" || c.Paths.AppsRoot == "" || c.Paths.SecretsDir == "" {
		return errors.New("paths.data_dir, paths.apps_root and paths.secrets_dir are required")
	}
	if err := c.normalizeRoles(); err != nil {
		return err
	}
	for _, v := range []int{
		c.Runtime.HeartbeatIntervalSec, c.Runtime.ClaimHoldSec, c.Runtime.LeaseTTLSec,
		c.Runtime.LeaseRenewSec, c.Runtime.JobTimeoutSec,
	} {
		if v <= 0 {
			return errors.New("runtime intervals and job_timeout_sec must be positive")
		}
	}
	if c.Runtime.LeaseRenewSec >= c.Runtime.LeaseTTLSec {
		return errors.New("runtime.lease_renew_sec must be smaller than lease_ttl_sec")
	}
	if c.Runtime.JavaBin == "" {
		c.Runtime.JavaBin = "java"
	}
	if c.HasRole(RoleOps) {
		if c.Ops.MaxConcurrent <= 0 {
			return errors.New("ops.max_concurrent must be positive")
		}
		if c.Ops.ApprovalTimeoutSec <= 0 {
			return errors.New("ops.approval_timeout_sec must be positive")
		}
		if c.Ops.PollIntervalSec <= 0 {
			c.Ops.PollIntervalSec = 2
		}
		if c.Ops.LLM.TimeoutSec <= 0 {
			c.Ops.LLM.TimeoutSec = 60
		}
		if c.Ops.LLM.Router == "" {
			c.Ops.LLM.Router = "auto"
		}
		switch c.Ops.LLM.Router {
		case "auto", "cloud", "local":
		default:
			return fmt.Errorf("invalid ops.llm.router %q", c.Ops.LLM.Router)
		}
		if len(c.Ops.Safety.WhitelistPaths) == 0 {
			return errors.New("ops.safety.whitelist_paths must not be empty when ops role is enabled")
		}
		for _, p := range c.Ops.Safety.WhitelistPaths {
			if !filepath.IsAbs(p) {
				return fmt.Errorf("ops.safety.whitelist_paths entry %q must be an absolute path", p)
			}
		}
	}
	if c.Logging.Level == "" {
		c.Logging.Level = "info"
	}
	if !strings.EqualFold(c.Logging.Level, "info") && !strings.EqualFold(c.Logging.Level, "debug") {
		return fmt.Errorf("logging.level must be info or debug, got %q", c.Logging.Level)
	}
	if c.Logging.MaxSizeMB <= 0 {
		c.Logging.MaxSizeMB = 50
	}
	if c.Logging.MaxBackups <= 0 {
		c.Logging.MaxBackups = 5
	}
	return nil
}

func (c *Config) normalizeRoles() error {
	if len(c.Agent.Roles) == 0 {
		c.Agent.Roles = []string{RoleDeploy}
	}
	seen := map[string]bool{}
	var roles []string
	for _, role := range c.Agent.Roles {
		role = strings.ToLower(strings.TrimSpace(role))
		if role != RoleDeploy && role != RoleOps {
			return fmt.Errorf("unknown agent role %q (want deploy or ops)", role)
		}
		if !seen[role] {
			seen[role] = true
			roles = append(roles, role)
		}
	}
	c.Agent.Roles = roles
	return nil
}

// HasRole 判断是否启用了某个角色
func (c *Config) HasRole(role string) bool {
	for _, r := range c.Agent.Roles {
		if r == role {
			return true
		}
	}
	return false
}

// DataPath 返回数据目录下的文件路径
func (c *Config) DataPath(elem ...string) string {
	return filepath.Join(append([]string{c.Paths.DataDir}, elem...)...)
}
