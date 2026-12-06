// Package sysinfo 采集本机标识信息，用于连接注册时上报给服务端。
// 开发者后台「活跃终端」弹窗的 终端标识(主机名)/操作系统 两列，
// 由服务端编排从注册报文 extras.hostname / extras.osVersion 读取，
// 因此这里必须在连接建立前填好这两个键。
package sysinfo

import "os"

// Hostname 返回本机主机名；获取失败时返回空串，
// 服务端对空值按「未上报」展示，不影响连接本身。
func Hostname() string {
	name, err := os.Hostname()
	if err != nil {
		return ""
	}
	return name
}

// OSVersion 返回面向人展示的操作系统描述（含系统名与版本号），
// 如 "macOS 26.3.2"、"linux 5.15.0-91-generic"、"windows 10.0.22631"。
// 各平台实现见 osversion_*.go；不依赖外部命令，CGO_ENABLED=0 交叉编译可用。
func OSVersion() string {
	return osVersion()
}
