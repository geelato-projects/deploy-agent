package tools

import (
	"io/fs"
	"path/filepath"
	"time"
)

// filepathWalkDelete 用 filepath.WalkDir 实现"匹配 + 可选删除"
//
// 参数：
//   - root:     遍历根目录
//   - pattern:  文件名 glob
//   - cutoff:   只处理 mtime 早于 cutoff 的文件
//   - dryRun:   true 则只统计不删除
//   - matched:  返回所有匹配到的文件
//   - deleted:  返回实际删除的文件
//   - totalSize: 累加匹配文件的总字节数
func filepathWalkDelete(
	root, pattern string,
	cutoff time.Time,
	dryRun bool,
	matched, deleted *[]string,
	totalSize *int64,
) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			// 跳过无权限的子目录
			return nil
		}
		if d.IsDir() {
			return nil
		}
		ok, _ := filepath.Match(pattern, d.Name())
		if !ok {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.ModTime().After(cutoff) {
			return nil
		}
		*matched = append(*matched, p)
		*totalSize += info.Size()
		if !dryRun {
			if rmErr := osRemove(p); rmErr == nil {
				*deleted = append(*deleted, p)
			}
		}
		return nil
	})
}
