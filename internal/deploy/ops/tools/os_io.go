package tools

import "os"

// 用一层薄包装方便测试 mock
func osRemove(p string) error { return os.Remove(p) }
