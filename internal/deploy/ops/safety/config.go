// Package safety 实现 Edge Agent 的任务执行安全管线。
//
// 这是整个方案最核心的模块：所有任务在真正执行前都要走这条管线，
// 防止 LLM 幻觉、prompt injection、误操作对生产环境造成破坏。
//
// 管线流程（pipeline.go 的 Pipeline.Execute）：
//  1. LLM 决策 → 选工具 + 生成参数
//  2. 参数黑名单/白名单校验
//  3. 危险等级判定 → HIGH/CRITICAL 触发人工审批（阻塞等待）
//  4. Dry-run 预演（中高危任务）
//  5. 真正执行
//  6. 全链路审计落库
package safety

import (
	"path/filepath"
	"strings"
)

// Config 安全配置（从 config.SafetyConfig 转换而来）
type Config struct {
	DryRunEnabled      bool
	WhitelistPaths     []string
	BlockedPatterns    []string
	ApprovalRiskLevels []string
	SandboxDir         string
	AllowedServices    []string
}

// IsServiceAllowed 服务是否在允许操作的白名单内（空白名单视为不允许）
func (c Config) IsServiceAllowed(service string) bool {
	for _, s := range c.AllowedServices {
		if s == service {
			return true
		}
	}
	return false
}

// IsPathAllowed 路径是否在白名单内
//
// 用绝对路径前缀匹配。target 会被先转成绝对路径。
// 例如 whitelist=[/var/log/] 则 /var/log/nginx/x.log 通过，/etc/passwd 不通过。
func (c Config) IsPathAllowed(target string) bool {
	if len(c.WhitelistPaths) == 0 {
		// 未配置白名单视为全部允许（仅 PoC）
		return true
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return false
	}
	for _, prefix := range c.WhitelistPaths {
		p, _ := filepath.Abs(prefix)
		if strings.HasPrefix(abs, p) {
			return true
		}
	}
	return false
}

// ContainsBlockedPattern 文本是否包含黑名单模式（防 prompt injection）
func (c Config) ContainsBlockedPattern(text string) bool {
	for _, pat := range c.BlockedPatterns {
		if strings.Contains(text, pat) {
			return true
		}
	}
	return false
}

// NeedsApproval 危险等级是否需要审批
func (c Config) NeedsApproval(level string) bool {
	for _, l := range c.ApprovalRiskLevels {
		if strings.EqualFold(l, level) {
			return true
		}
	}
	return false
}
