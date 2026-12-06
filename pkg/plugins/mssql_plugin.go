package plugins

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"time"

	mssql "github.com/microsoft/go-mssqldb"
	_ "github.com/microsoft/go-mssqldb/integratedauth/krb5"
	"github.com/microsoft/go-mssqldb/msdsn"

	"github.com/open-dingtalk/dingtalk-stream-sdk-go/payload"
	"github.com/open-dingtalk/ipaas-agent/pkg/config"
	"github.com/open-dingtalk/ipaas-agent/pkg/logger"
	v1 "github.com/open-dingtalk/ipaas-agent/pkg/plugins/v1"
)

// MYSQLPlugin 结构体定义 MySQL 插件
type MSSQLPlugin struct {
	Name                 string
	AllowRemote          bool
	LessCommonParameters string // 不常用参数 (如: encrypt=disable;trustServerCertificate=true)
	Configs              []Body
	mu                   sync.RWMutex
}

// ADO 同义键只在驱动的 key=value 解析路径生效，URL query 形态需自行映射到规范键（对齐 msdsn.adoSynonyms）
var mssqlADOSynonyms = map[string]string{
	"application name":          "app name",
	"data source":               "server",
	"address":                   "server",
	"network address":           "server",
	"addr":                      "server",
	"user":                      "user id",
	"uid":                       "user id",
	"initial catalog":           "database",
	"column encryption setting": "columnencryption",
}

// splitMSSQLServer 拆解 ADO 风格的 server 写法："[tcp:|admin:]host[\instance][,port]"。
//
// 驱动只在 key=value（ADO）连接串里认这种写法；本插件为了防止凭据注入连接参数改用了 URL 形态，
// 协议前缀和 ",端口" 就得自己拆，否则会被当成字面主机名去解析
// （SSMS、JDBC 文档里 "10.0.0.1,1433"、"tcp:10.0.0.1" 都是常见写法，旧版连接串能正常解析）。
// 拆分规则对齐 msdsn.splitConnectionString：先去首尾空格，再摘协议前缀，最后按逗号拆端口。
// 返回的 server 仍可能带 "\实例名"，由调用方按用途处理。
func splitMSSQLServer(raw string) (protocol, server, port string) {
	server = strings.TrimSpace(raw)
	for _, prefix := range []string{"tcp", "admin"} {
		if rest, found := strings.CutPrefix(server, prefix+":"); found {
			protocol = prefix
			server = rest
		}
	}
	// 与驱动一致：只有恰好一个逗号且逗号后非空才视为端口
	if h, p, found := strings.Cut(server, ","); found && !strings.Contains(p, ",") && strings.TrimSpace(p) != "" {
		server = strings.TrimSpace(h)
		port = strings.TrimSpace(p)
	}
	return protocol, server, port
}

func mssqlDSN(body *Body, lessCommon string) string {
	// host 字段同样接受 ADO 写法。其中自带的端口不采用：旧版连接串是
	// "server=<host>;port=<port>;..."，port 键写在后面，始终覆盖 server 里的端口，这里保持同一优先级。
	protocol, server, _ := splitMSSQLServer(body.Host)
	// 驱动通过 URL.Path 识别命名实例，不能将反斜杠编码到 Host 中。
	host, instance, _ := strings.Cut(server, `\`)
	query := url.Values{"database": []string{body.Database}}
	if protocol != "" {
		query.Set("protocol", protocol)
	}
	// 不常用参数为 "k=v;k=v" 形式，并入 URL query；同名键覆盖前值，与旧连接串尾部拼接语义一致。
	// 键统一小写（msdsn URL 路径按 map 遍历 lower 覆盖，大小写变体并存时胜者随机）；
	// 键值两侧去空格（旧 ADO 路径 trim 值，URL 路径不 trim，"encrypt= disable" 否则解析失败）。
	for _, pair := range strings.Split(lessCommon, ";") {
		k, v, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		if k == "" {
			continue
		}
		if canonical, found := mssqlADOSynonyms[k]; found {
			k = canonical
		}
		v = strings.TrimSpace(v)
		if k == "server" {
			// ADO server 允许 "协议:host,port" 形态；URL 形态 host/port/协议分属不同字段，需拆开。
			// 这里的端口要采用：不常用参数拼在旧连接串末尾，优先级高于 port 字段。
			p, s, port := splitMSSQLServer(v)
			if p != "" {
				query.Set("protocol", p)
			}
			if port != "" {
				query.Set("port", port)
			}
			v = s
		}
		query.Set(k, v)
	}
	// URL 形式由驱动解析，凭据中的 ; = 等特殊字符不会注入连接参数
	u := &url.URL{
		Scheme:   "sqlserver",
		User:     url.UserPassword(body.User, body.Password),
		Host:     dbAddr(host, int(body.Port)),
		Path:     instance,
		RawQuery: query.Encode(),
	}
	return u.String()
}

// mssqlConfig 解析连接串并补上连接级读写期限。
//
// go-mssqldb 只有拨号阶段看 ctx；TCP 连上之后的 prelogin / TLS / login 往返是裸的阻塞读写，
// 对端接了连接却不回话时会一直挂住（实测 timeout.db_ms=1000 时 25 秒仍未返回）。
// 驱动提供的唯一手段是 ConnTimeout：每次读写前把连接期限设为"现在 + ConnTimeout"。
// 取值用 timeout.db_ms 本身是安全的：整次查询已经被同一个时长的 ctx 包住，
// 任何单次读写都不可能合法地超过它，所以不会误杀慢查询，只是给握手阶段补上兜底。
// 用户在 less_common_parameters 里显式写了 connection timeout 时以用户的为准。
func mssqlConfig(body *Body, lessCommon string, timeout time.Duration) (msdsn.Config, error) {
	cfg, err := msdsn.Parse(mssqlDSN(body, lessCommon))
	if err != nil {
		return cfg, err
	}
	if cfg.ConnTimeout <= 0 {
		cfg.ConnTimeout = timeout
	}
	return cfg, nil
}

// getConnection 创建数据库连接。go-mssqldb 的 sql.Open 惰性解析，这里在建连前完成解析，
// 解析失败即刻返回脱敏诊断，原因只写本地日志。
func (p *MSSQLPlugin) GetConnection(body *Body) (*sql.DB, error) {
	p.mu.RLock()
	lessCommon := p.LessCommonParameters
	p.mu.RUnlock()
	cfg, err := mssqlConfig(body, lessCommon, config.GetTimeoutConfig().DBTimeout())
	if err != nil {
		logger.Log1.WithField("cause", parseCauseForLog(err, body)).
			Error("sqlserver 连接串解析失败，请检查 host / port 与 auth.mssql.less_common_parameters")
		return nil, ErrConnParamsInvalid
	}
	return sqlOpenDB(mssql.NewConnectorConfig(cfg)), nil
}

// doSQLExecute 执行SQL查询
func (p *MSSQLPlugin) DoSQLExecute(ctx context.Context, body *Body) (qr *QueryResult) {
	startTime := time.Now()
	defer func() {
		if qr != nil && qr.Message != "success" {
			logger.Log1.WithField("cost", time.Since(startTime).String()).Errorf("SQL查询结束")
		} else {
			logger.Log1.WithField("cost", time.Since(startTime).String()).Infof("SQL查询结束")
		}
	}()

	// 获取数据库连接
	db, err := p.GetConnection(body)
	if err != nil {
		logger.Log1.WithField("error", err).Error("获取数据库连接失败")
		return &QueryResult{
			Result:  nil,
			Columns: nil,
			Message: err.Error(),
		}
	}
	defer db.Close()

	logger.Log1.WithField("sql", body.SQL).Info("执行SQL")
	// 建连、执行、读完结果集共用一个期限，避免慢查询把这次回调一直挂住
	queryCtx, cancelQuery := newQueryContext(ctx)
	defer cancelQuery()

	rows, err := db.QueryContext(queryCtx, body.SQL)
	if err != nil {
		return queryFailure(queryCtx, "SQL查询失败", err, body)
	}
	defer rows.Close()

	// 获取列名
	columns, err := rows.Columns()
	if err != nil {
		return queryFailure(queryCtx, "获取列名失败", err, body)
	}

	// 获取列的类型信息
	columnTypes, err := rows.ColumnTypes()
	if err != nil {
		return queryFailure(queryCtx, "获取列类型失败", err, body)
	}

	// 准备结果集
	var result []map[string]interface{}
	var skips scanSkips
	rowCount := 0

	// 扫描每一行
	for rows.Next() {
		rowCount++
		logger.Log1.WithField("rowCount", rowCount).Debugf("正在处理第 %d 行数据", rowCount)
		// 创建一个切片，用于存储一行的值
		values := make([]interface{}, len(columns))
		for i, colType := range columnTypes {
			// 根据列的扫描类型创建对应的变量
			dbType := colType.DatabaseTypeName()
			if colType.ScanType() == nil {
				logger.Log1.WithFields(map[string]interface{}{
					"column": columns[i],
					"type":   dbType,
				}).Warn("列的扫描类型为空")
				var v interface{}
				values[i] = &v
				continue
			}
			values[i] = reflect.New(colType.ScanType()).Interface()
			// 根据数据库类型创建对应的变量
			switch dbType {
			case "DECIMAL", "NUMERIC", "FLOAT", "REAL":
				var v float64
				values[i] = &v
			case "BIGINT", "INT", "SMALLINT", "TINYINT":
				var v int64
				values[i] = &v
			case "BIT":
				var v bool
				values[i] = &v
			case "DATETIME", "DATETIME2", "DATE", "TIME":
				var v time.Time
				values[i] = &v
			default: // VARCHAR, NVARCHAR, CHAR, NCHAR, TEXT 等
				var v string
				values[i] = &v
			}
		}

		// 扫描行数据
		err := rows.Scan(values...)
		if err != nil {
			// 逐行跳过是历史行为；这里只计数，读完后汇总成一条告警，避免大结果集逐行刷 Error
			skips.add(rowCount, err)
			continue
		}

		// 将行数据转换为 map
		row := make(map[string]interface{})
		for i, col := range columns {
			// 处理指针类型，获取实际的值
			// row[col] = *(values[i].(*interface{}))
			val := values[i]
			if bv, ok := val.(*interface{}); ok {
				row[col] = *bv
			} else {
				row[col] = val
			}
		}
		result = append(result, row)
	}
	// rows.Next() 返回 false 不代表读完：超时、连接中断同样会结束循环，必须看 rows.Err()
	if err := rows.Err(); err != nil {
		return rowsErrorResult(queryCtx, err, len(result), body)
	}
	skips.report(len(result), body)

	return &QueryResult{
		Result:  result,
		Columns: columns,
		Message: "success",
	}
}

func (p *MSSQLPlugin) findConfigByKey(key string) *Body {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, config := range p.Configs {
		if config.ConfigKey == key {
			logger.Log1.WithField("config", config.Masked()).Info("找到配置")
			return &config
		}
	}
	return nil
}

func NewMSSQLPlugin() *MSSQLPlugin {
	return &MSSQLPlugin{
		Name: "mssql_plugin",
	}
}

func (p *MSSQLPlugin) Init() error {
	snapshot := config.Snapshot()
	// 解析失败保留旧配置；解码错误可能包含密码原值，不可向上透传。
	var sqlConfigs []Body
	if err := snapshot.UnmarshalKey("plugins.mssql", &sqlConfigs); err != nil {
		return fmt.Errorf("解析 MSSQL 配置出错: 请检查 plugins.mssql 的配置结构和字段类型")
	}
	allowRemote := snapshot.GetBool("auth.mssql.allow_remote")

	p.mu.Lock()
	p.Configs = sqlConfigs
	p.AllowRemote = allowRemote
	p.LessCommonParameters = snapshot.GetString("auth.mssql.less_common_parameters")
	lessCommon := p.LessCommonParameters
	p.mu.Unlock()

	logger.Log1.
		WithField("插件名", p.Name).
		WithField("配置列表", maskedBodies(sqlConfigs)).
		WithField("允许远程配置", allowRemote).
		WithField("不常用参数", lessCommon).
		Info("插件已初始化")
	return nil
}

func (p *MSSQLPlugin) HandleMessage(ctx context.Context, df *v1.DFWrap) (*payload.DataFrameResponse, error) {
	// 初始化 Data
	data, err := df.GetPluginDataWithType(reflect.TypeOf(Body{}))

	if err != nil {
		return payload.NewErrorDataFrameResponse(err), err
	}

	remoteConf := data.(*Body)
	p.mu.RLock()
	allowRemote := p.AllowRemote
	p.mu.RUnlock()
	if remoteConf.ConfigKey == "" && allowRemote {
		logger.Log1.WithField("config", remoteConf.Masked()).Info("使用远程配置")
	} else {
		localConf := p.findConfigByKey(remoteConf.ConfigKey)
		if localConf == nil {
			logger.Log1.WithField("configKey", remoteConf.ConfigKey).
				WithField("是否允许远程配置", allowRemote).
				Error("未找到配置或不允许远程配置")
			return payload.NewErrorDataFrameResponse(fmt.Errorf("未找到配置或不允许远程配置: %s", remoteConf.ConfigKey)), nil
		}
		remoteConf.completeFrom(localConf)
	}

	callBackResponse := &CallbackResponse{
		Response: p.DoSQLExecute(ctx, remoteConf),
	}

	resp := payload.NewSuccessDataFrameResponse()

	resp.SetJson(callBackResponse)

	return resp, nil
}

func (p *MSSQLPlugin) Close() error {
	// 关闭插件
	logger.Log1.WithField("plugin", p.Name).Info("插件已关闭")
	return nil
}
