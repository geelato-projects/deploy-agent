// Package version 暴露编译期注入的版本信息。
// 通过 -ldflags 在构建时注入，见根目录 Makefile。
package version

import "fmt"

// 以下变量由 Makefile 的 LDFLAGS 注入；默认值为 "dev"
var (
	Version   = "dev"
	BuildTime = "unknown"
	GoVersion = "unknown"
)

// String 返回完整版本字符串
func String() string {
	return fmt.Sprintf("%s (built %s with %s)", Version, BuildTime, GoVersion)
}
