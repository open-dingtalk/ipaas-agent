//go:build linux

package sysinfo

import "golang.org/x/sys/unix"

// osVersion 取内核发行号（uname -r），如 "linux 5.15.0-91-generic"。
// linux 发行版繁多且无统一产品版本接口，内核版本是最稳定的口径。
func osVersion() string {
	var uts unix.Utsname
	if err := unix.Uname(&uts); err != nil {
		return "linux"
	}
	b := make([]byte, 0, len(uts.Release))
	for _, c := range uts.Release {
		if c == 0 {
			break
		}
		b = append(b, c)
	}
	return "linux " + string(b)
}
