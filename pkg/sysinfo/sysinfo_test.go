package sysinfo

import (
	"runtime"
	"strings"
	"testing"
)

func TestHostnameNonEmpty(t *testing.T) {
	if Hostname() == "" {
		t.Fatal("Hostname() 在本机不应为空")
	}
}

func TestOSVersionDisplay(t *testing.T) {
	// 各平台展示名：darwin 用产品名 macOS（而非内核名 darwin），其余用 GOOS。
	wantPrefix := runtime.GOOS + " "
	if runtime.GOOS == "darwin" {
		wantPrefix = "macOS "
	}
	v := OSVersion()
	if !strings.HasPrefix(v, wantPrefix) {
		t.Fatalf("OSVersion()=%q 应以 %q 开头", v, wantPrefix)
	}
	if strings.TrimSpace(strings.TrimPrefix(v, wantPrefix)) == "" {
		t.Fatalf("OSVersion()=%q 缺少版本号部分", v)
	}
}
