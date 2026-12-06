// Package buildinfo 存放构建期注入的标识（发布流水线用 ldflags -X 写入，
// 本地 go build 不注入时保持 DEV）。独立成包是为了让 pkg/client 等下游包
// 能读到版本号（注册 extras 上报），而不必 import main。
package buildinfo

var (
	// Version 是网关发布版本（如 1.0.0），注册时经 extras.version 上报服务端。
	Version string = "DEV"
	// BuildTime 是构建时间戳，仅用于启动日志排查。
	BuildTime string = "DEV"
	// GitCommit 是构建对应的提交短 SHA，仅用于启动日志排查。
	GitCommit string = "DEV"
)
