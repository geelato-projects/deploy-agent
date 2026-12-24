//go:build !windows

package platform

import (
	"os/user"
)

// CurrentUsername 返回当前运行用户名（用于审计）
func CurrentUsername() string {
	u, err := user.Current()
	if err != nil {
		return "unknown"
	}
	return u.Username
}

// ServiceCtl 服务控制命令（Linux: systemctl）
func ServiceCtl() string {
	return "systemctl"
}
