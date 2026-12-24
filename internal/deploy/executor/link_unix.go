//go:build unix

package executor

import "os"

// makeLink 建符号链接。用相对目标，应用目录整体搬走后链接仍然有效；rename 替换是原子的。
func makeLink(link, relTarget, _ string) error {
	return os.Symlink(relTarget, link)
}
