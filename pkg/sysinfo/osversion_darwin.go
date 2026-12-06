//go:build darwin

package sysinfo

import "golang.org/x/sys/unix"

// osVersion 返回 macOS 产品版本（如 "macOS 26.3.2"）。
// 不能用 uname 的 Release：那是 Darwin 内核版本（25.3.0），与用户认知的
// macOS 版本号（26.3.2）不一致，弹窗「操作系统」列会显得错误。
// kern.osproductversion 自 macOS 10.13 起可用，sysctl 纯 Go 读取无需外部命令。
func osVersion() string {
	v, err := unix.Sysctl("kern.osproductversion")
	if err != nil || v == "" {
		return "macOS"
	}
	return "macOS " + v
}
