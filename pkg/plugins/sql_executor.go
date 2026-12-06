package plugins

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"

	"github.com/open-dingtalk/ipaas-agent/pkg/config"
	"github.com/open-dingtalk/ipaas-agent/pkg/logger"
	v1 "github.com/open-dingtalk/ipaas-agent/pkg/plugins/v1"
)

type SQLExecutor interface {
	GetConnection(body *Body) (*sql.DB, error)
	// ctx 是本次回调的上下文：上游取消时查询随之取消。
	DoSQLExecute(ctx context.Context, body *Body) *QueryResult
}

// 测试缝：读取到一半超时、行扫描失败这类路径在真实数据库上无法稳定复现，
// 单测通过替换这两个变量接入假驱动。生产代码不改它们。
var (
	sqlOpen   = sql.Open
	sqlOpenDB = sql.OpenDB
)

// newQueryContext 给"建连 + 执行 + 读完结果集"整体加上 timeout.db_ms 的期限。
// 以调用方 ctx 为父，而不是 context.Background()：否则上游已经放弃这次调用，
// 查询仍会一直跑到超时，结果也无处可回。
func newQueryContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return v1.WithDBTimeout(ctx, config.GetTimeoutConfig().DBTimeout())
}

// queryErrorMessage 生成回传给调用方的失败文案：
// 超时 / 取消统一成 LOCAL_AGENT_DB_* 稳定错误码；其余错误原样返回，但先过凭据兜底脱敏。
func queryErrorMessage(queryCtx context.Context, err error, body *Body) string {
	if ctxErr := v1.DBContextError(queryCtx, err); ctxErr != nil {
		return ctxErr.Error()
	}
	return scrubCredential(err.Error(), body)
}

// queryFailure 处理执行 / 取列信息阶段的失败：原始错误（凭据打码）写本地日志，
// 回传给调用方的是 queryErrorMessage 处理过的文案。四个数据库插件共用，保证两边口径一致。
func queryFailure(queryCtx context.Context, stage string, err error, body *Body) *QueryResult {
	logger.Log1.WithField("error", maskCredentialForLog(err.Error(), body)).Error(stage)
	return &QueryResult{Message: queryErrorMessage(queryCtx, err, body)}
}

// rowsErrorResult 处理"结果集没读完就结束"的情况。
//
// rows.Next() 返回 false 既可能是读完了，也可能是中途出错：最常见的是 timeout.db_ms 到期
// （首行在期限内返回、但读完全部行超时），其次是连接中断。两者只能靠循环结束后的 rows.Err() 区分。
// 出错时已读到的行一律丢弃、整体按失败返回：半截结果配上 success，调用方会把它当成完整数据。
func rowsErrorResult(queryCtx context.Context, err error, rowsRead int, body *Body) *QueryResult {
	logger.Log1.WithFields(map[string]interface{}{
		"error":    maskCredentialForLog(err.Error(), body),
		"rowsRead": rowsRead,
	}).Error("读取结果集中途失败，已读到的行不返回")
	return &QueryResult{Message: queryErrorMessage(queryCtx, err, body)}
}

// scanSkips 汇总一次查询里因 Scan 失败而被跳过的行。
//
// 跳过本身是历史行为，这里不改（改成整体失败或补 nil 都会改变调用方拿到的数据）；
// 但原先 MySQL / PG / Oracle 是完全静默跳过，MSSQL 是每行打一条 Error，
// 前者无从排查，后者大结果集会刷屏。统一成每次查询最多一条汇总告警。
type scanSkips struct {
	count    int
	firstRow int
	first    error
}

// add 记录一次扫描失败；row 是结果集中从 1 开始的行号。
func (s *scanSkips) add(row int, err error) {
	if s.count == 0 {
		s.firstRow = row
		s.first = err
	}
	s.count++
}

// report 在读完结果集后调用；returned 是实际返回的行数。
func (s *scanSkips) report(returned int, body *Body) {
	if s.count == 0 {
		return
	}
	logger.Log1.WithFields(map[string]interface{}{
		"skipped":  s.count,
		"returned": returned,
		"firstRow": s.firstRow,
		// Scan 错误可能带上列值，凭据打码后再落日志
		"firstError": maskCredentialForLog(s.first.Error(), body),
	}).Warn("部分行扫描失败已被跳过，返回的结果集不完整")
}

// URL 及内层解析错误都可能携带凭据，只保留静态诊断，不包装原错误。
func safeDSNError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return errors.New("解析数据库连接 URL 出错: 请检查主机名、端口和连接配置")
	}
	return err
}

// ErrConnParamsInvalid 是连接串解析失败回传给调用方的固定诊断：驱动原始错误可能携带用户连接参数
// （含凭据），不允许越过响应边界。具体原因经 parseCauseForLog 处理后只写本地日志。
var ErrConnParamsInvalid = errors.New("数据库连接参数无效，请检查连接配置")

// credentialScrubbedMessage 是 scrubCredential 命中后的固定文案。
//
// 不沿用 ErrConnParamsInvalid 的"连接参数无效"：会命中兜底的多半是鉴权失败、建连失败这类
// 运行期错误（例如账号与密码同名时的 Access denied），说成"参数无效"会把排查引到错误的方向。
// 也不改成"只打码命中的子串"：密码很短时，按子串打码的位置本身就会把密码泄露出去。
// 代价是密码恰好是常见词（root、password、postgres）时，普通报错也会被整条替换，
// 所以文案把人引到本地日志：那里保留了打码后的原始错误（见 maskCredentialForLog）。
const credentialScrubbedMessage = "数据库返回的错误信息中包含连接凭据，已隐藏；原始错误（凭据已打码）见本地网关日志 log1.txt，请核对账号、密码与连接配置"

// parseCauseForLog 生成"连接串解析失败"写入本地日志的原因。
//
// url.Error 会回显整条连接 URL（含账号密码），只给固定说明；其余解析错误
// （例如 less_common_parameters 写错时的 invalid encrypt 'disabled'）是排查配置的唯一线索，
// 过一遍凭据兜底后记录。此前这里一律不落日志，配置写错时本地和云端都看不到原因。
func parseCauseForLog(err error, body *Body) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return "连接 URL 无法解析，请检查主机名与端口（原始错误会回显完整连接串，已隐藏）"
	}
	return maskCredentialForLog(err.Error(), body)
}

// maskCredentialForLog 生成写入本地日志的错误文本：凭据（明文及两种 URL 转义形态）替换成 ******，其余保留。
//
// 与回传调用方的 scrubCredential 故意不同：回传走"整条替换"，因为打码位置会泄露短密码；
// 本地日志和 config.yml 在同一台机器上，读得到日志的人本来就读得到密码，
// 这里更重要的是把报错原因留下来，否则兜底命中时本地和云端都无从排查。
func maskCredentialForLog(msg string, body *Body) string {
	if body == nil {
		return msg
	}
	// 连接串可能内含密码，先替换较长的连接串
	for _, secret := range []string{body.ConnString, body.Password} {
		if secret == "" {
			continue
		}
		for _, form := range []string{secret, url.QueryEscape(secret), url.PathEscape(secret)} {
			msg = strings.ReplaceAll(msg, form, "******")
		}
	}
	return msg
}

// openDB 在 DSN 解析边界统一脱敏：所有解析错误一律返回固定诊断，不按错误类型挑选。
func openDB(driver, dsn string, body *Body) (*sql.DB, error) {
	db, err := sqlOpen(driver, dsn)
	if err != nil {
		logger.Log1.WithField("cause", parseCauseForLog(err, body)).
			Errorf("%s 连接串解析失败", driver)
		return nil, ErrConnParamsInvalid
	}
	return db, nil
}

// scrubCredential 兜底脱敏：部分驱动惰性解析，建连/解析错误在 Query 内才出现，
// 错误文本可能回显连接串与凭据；凡包含凭据的错误一律替换为固定文案。
// DSN 构造会做 URL 转义（url.UserPassword / Oracle BuildUrl），错误回显的可能是
// 编码形态（如 p@ss → p%40ss），明文与两种转义形态都要检测。
func scrubCredential(msg string, body *Body) string {
	if body == nil {
		return msg
	}
	containsSecret := func(secret string) bool {
		if secret == "" {
			return false
		}
		if strings.Contains(msg, secret) {
			return true
		}
		if esc := url.QueryEscape(secret); esc != secret && strings.Contains(msg, esc) {
			return true
		}
		if esc := url.PathEscape(secret); esc != secret && strings.Contains(msg, esc) {
			return true
		}
		return false
	}
	if containsSecret(body.Password) || containsSecret(body.ConnString) {
		return credentialScrubbedMessage
	}
	return msg
}

type FlexInt int

func (fi *FlexInt) UnmarshalJSON(data []byte) error {
	// 尝试作为数字解析
	var i int
	if err := json.Unmarshal(data, &i); err == nil {
		*fi = FlexInt(i)
		return nil
	}

	// 尝试作为字符串解析
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}

	// 将字符串转换为整数
	if s == "" {
		return nil
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return err
	}

	*fi = FlexInt(v)
	return nil
}

// Body 结构体定义数据库连接参数
type Body struct {
	Host     string  `json:"host,omitempty" mapstructure:"host,omitempty"`
	Port     FlexInt `json:"port,omitempty" mapstructure:"port,omitempty"`
	User     string  `json:"user,omitempty" mapstructure:"user,omitempty"`
	Password string  `json:"password,omitempty" mapstructure:"password,omitempty"`
	Database string  `json:"database,omitempty" mapstructure:"database,omitempty"`
	SQL      string  `json:"sql,omitempty" mapstructure:"sql,omitempty"`
	// 以下字段 Oracle DB 专用
	ServiceName string `json:"service_name,omitempty" mapstructure:"service_name,omitempty"`
	SID         string `json:"sid,omitempty" mapstructure:"sid,omitempty"`
	// 以下字段用于本地网关配置
	Address    string `json:"address,omitempty" mapstructure:"address,omitempty"`
	ConfigKey  string `json:"config_key,omitempty" mapstructure:"config_key,omitempty"`
	ConnString string `json:"connection_str,omitempty" mapstructure:"connection_str,omitempty"`
}

// 白名单副本避免 SQL 和未来新增字段意外泄密，且不修改原始配置。
func (b Body) Masked() Body {
	masked := Body{
		Host:        b.Host,
		Port:        b.Port,
		User:        b.User,
		Database:    b.Database,
		ServiceName: b.ServiceName,
		SID:         b.SID,
		Address:     b.Address,
		ConfigKey:   b.ConfigKey,
	}
	if b.Password != "" {
		masked.Password = "******"
	}
	if b.ConnString != "" {
		masked.ConnString = "******"
	}
	return masked
}

func maskedBodies(bodies []Body) []Body {
	masked := make([]Body, len(bodies))
	for i, b := range bodies {
		masked[i] = b.Masked()
	}
	return masked
}

// 从本地配置中完善 Body
func (b *Body) completeFrom(other *Body) {
	b.Host = other.Host
	b.Port = other.Port
	b.User = other.User
	b.Password = other.Password
	b.Database = other.Database
	if other.SQL != "" {
		b.SQL = other.SQL
	}
	b.Address = other.Address
	b.ConfigKey = other.ConfigKey
	b.ConnString = other.ConnString
	// Oracle DB 专用
	b.ServiceName = other.ServiceName
	b.SID = other.SID
}

// QueryResult 结构体定义查询结果
type QueryResult struct {
	Result  []map[string]interface{} `json:"result" mapstructure:"result,omitempty"`
	Columns []string                 `json:"columns" mapstructure:"columns,omitempty"`
	Message string                   `json:"message" mapstructure:"message,omitempty"`
}
