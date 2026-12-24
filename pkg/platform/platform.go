// Package platform 封装跨平台（Linux/Windows）的差异。
// 通过 build tag 在编译期选择对应的实现。
package platform

import "runtime"

// Info 当前系统信息
type Info struct {
	OS   string // linux | windows | darwin
	Arch string // amd64 | arm64
}

// Current 返回当前系统信息
func Current() Info {
	return Info{OS: runtime.GOOS, Arch: runtime.GOARCH}
}

// IsLinux / IsWindows 便捷判断
func IsLinux() bool   { return runtime.GOOS == "linux" }
func IsWindows() bool { return runtime.GOOS == "windows" }
