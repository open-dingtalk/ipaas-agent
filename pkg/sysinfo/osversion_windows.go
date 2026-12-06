//go:build windows

package sysinfo

import (
	"fmt"

	"golang.org/x/sys/windows"
)

// osVersion 用 RtlGetVersion 取真实系统版本（不受兼容性 manifest 影响），
// 形如 "windows 10.0.22631"（Win11 23H2 也报 10.0 主版本，这是微软的版本号约定）。
func osVersion() string {
	v := windows.RtlGetVersion()
	return fmt.Sprintf("windows %d.%d.%d", v.MajorVersion, v.MinorVersion, v.BuildNumber)
}
