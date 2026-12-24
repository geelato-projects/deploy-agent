package executor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// readLink 返回链接指向的绝对路径；链接不存在时返回空串。
// 链接位置上是一个普通目录时拒绝继续，避免误删真实数据。
func readLink(link string) (string, error) {
	target, err := os.Readlink(link)
	if err == nil {
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(link), target)
		}
		return filepath.Clean(target), nil
	}
	if _, statErr := os.Lstat(link); statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return "", nil
		}
		return "", statErr
	}
	return "", fmt.Errorf("%s exists but is not a link, refusing to replace it", link)
}

// replaceLink 让 link 指向新的目标：先在旁边建好新链接，再一步换过去。
func replaceLink(link, relTarget, absTarget string) error {
	tmp := link + ".tmp"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := makeLink(tmp, relTarget, absTarget); err != nil {
		return err
	}
	err := os.Rename(tmp, link)
	if err == nil {
		return nil
	}
	// 已有的链接无法被 rename 直接覆盖时，退化为先删后建；这里只删链接本身，不动它指向的目录
	if _, rerr := os.Readlink(link); rerr != nil {
		os.Remove(tmp)
		return err
	}
	if rmErr := os.Remove(link); rmErr != nil {
		os.Remove(tmp)
		return rmErr
	}
	if rerr := os.Rename(tmp, link); rerr != nil {
		return fmt.Errorf("%v (after removing the old link: %v)", rerr, err)
	}
	return nil
}
