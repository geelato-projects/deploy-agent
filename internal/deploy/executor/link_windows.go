//go:build windows

package executor

import (
	"fmt"
	"os"
	"os/exec"
)

// makeLink 优先建符号链接；没有软链权限（非管理员且未开开发者模式）时退回 junction，它不需要特权。
// 两种链接的目标都必须是绝对路径。
func makeLink(link, _, absTarget string) error {
	err := os.Symlink(absTarget, link)
	if err == nil {
		return nil
	}
	out, jerr := exec.Command("cmd", "/c", "mklink", "/J", link, absTarget).CombinedOutput()
	if jerr != nil {
		return fmt.Errorf("symlink: %v; junction: %v: %s", err, jerr, out)
	}
	return nil
}
