package v1

import "time"

// 数据库动作超时（毫秒）的默认值与允许范围。
const (
	// DefaultDBTimeoutMS 未配置或配置为非正数时使用
	DefaultDBTimeoutMS = 60000
	// MinDBTimeoutMS 下限。这个配置的单位是毫秒，最常见的误配是按秒写成 30、60，
	// 不设下限的话所有数据库动作都会在几十毫秒内超时，而且看不出是配置问题。
	MinDBTimeoutMS = 1000
	// MaxDBTimeoutMS 上限（1 小时）。平台侧等不了这么久，这里只是防止写错数量级，
	// 同时保证换算成 time.Duration 时不会溢出。
	MaxDBTimeoutMS = 3600000
)

// TimeoutConfig 本地网关侧的超时配置，单位统一为毫秒。
//
// 只有数据库动作的超时由本地配置决定。HTTP 动作的超时由平台随请求下发，
// 本地只做"未下发时取默认值、超过上限时截断"，规则固定在 plugins/v1.NormalizeHTTPTimeout。
type TimeoutConfig struct {
	// DBMS 一次数据库动作从建立连接到取完结果的总时长
	DBMS int
}

// NormalizeDBTimeoutMS 返回实际生效的数据库超时毫秒数：
// 非正数用默认值，其余收敛到 [MinDBTimeoutMS, MaxDBTimeoutMS]。
func NormalizeDBTimeoutMS(ms int) int {
	switch {
	case ms <= 0:
		return DefaultDBTimeoutMS
	case ms < MinDBTimeoutMS:
		return MinDBTimeoutMS
	case ms > MaxDBTimeoutMS:
		return MaxDBTimeoutMS
	default:
		return ms
	}
}

func (c *TimeoutConfig) Complete() {
	c.DBMS = NormalizeDBTimeoutMS(c.DBMS)
}

// DBTimeout 返回单次数据库操作（连接 + 查询 + 读取结果）的超时。
func (c *TimeoutConfig) DBTimeout() time.Duration {
	return time.Duration(NormalizeDBTimeoutMS(c.DBMS)) * time.Millisecond
}
