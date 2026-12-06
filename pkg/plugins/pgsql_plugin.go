package plugins

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	_ "github.com/lib/pq"
	"github.com/open-dingtalk/dingtalk-stream-sdk-go/payload"
	"github.com/open-dingtalk/ipaas-agent/pkg/config"
	"github.com/open-dingtalk/ipaas-agent/pkg/logger"
	v1 "github.com/open-dingtalk/ipaas-agent/pkg/plugins/v1"
)

type PGSQLPlugin struct {
	Name        string
	AllowRemote bool
	Configs     []Body
	mu          sync.RWMutex
}

// pq keyword/value 连接串的值须单引号包裹并转义 \ 与 '，防止凭据注入连接参数
var pgValueEscaper = strings.NewReplacer(`\`, `\\`, `'`, `\'`)

func pgQuote(v string) string {
	return "'" + pgValueEscaper.Replace(v) + "'"
}

// pgConnectTimeoutSeconds 把 timeout.db_ms 换算成 pq 的 connect_timeout（单位秒，向上取整，至少 1）。
//
// 必须显式给：pq 只有带 connect_timeout 时才会给"TCP 建连 + 启动握手"设置截止时间；
// 不带的话，TCP 已连上但对端迟迟不回握手包（端口填成了别的服务、被中间设备吞包）时，
// 握手读没有任何期限，QueryContext 的 ctx 也管不到，这次回调会一直挂着。
func pgConnectTimeoutSeconds(timeout time.Duration) int {
	seconds := int((timeout + time.Second - 1) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	return seconds
}

func pgDSN(body *Body, timeout time.Duration) string {
	return fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=disable connect_timeout=%d",
		pgQuote(body.Host), body.Port, pgQuote(body.User), pgQuote(body.Password), pgQuote(body.Database),
		pgConnectTimeoutSeconds(timeout))
}

func (p *PGSQLPlugin) GetConnection(body *Body) (*sql.DB, error) {
	return openDB("postgres", pgDSN(body, config.GetTimeoutConfig().DBTimeout()), body)
}

// doSQLExecute 执行SQL查询
func (p *PGSQLPlugin) DoSQLExecute(ctx context.Context, body *Body) (qr *QueryResult) {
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
	// 这个期限只管得住建连和握手，管不住 PG 的执行与取数阶段：
	// pq 的 connect_timeout 在启动握手结束后就把 socket 期限清零（conn.go 里 SetDeadline(time.Time{})），
	// 之后 ctx 到期只由 watchCancel 另开一条连接向服务端发 cancel，并不关闭正在读的主连接。
	// 因此链路被中间设备吞包（服务端收不到 cancel、也再没有包回来）时，rows.Next() 会一直阻塞，
	// 这次回调挂住的时间不受 timeout.db_ms 约束。Oracle / MSSQL 有驱动级读写期限兜底，PG 没有。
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
	rowNum := 0

	// 扫描每一行
	for rows.Next() {
		rowNum++
		// 创建一个切片，用于存储一行的值
		values := make([]interface{}, len(columns))
		for i, colType := range columnTypes {
			// 根据列的扫描类型创建对应的变量
			values[i] = reflect.New(colType.ScanType()).Interface()
		}

		// 扫描行数据
		err := rows.Scan(values...)
		if err != nil {
			// 逐行跳过是历史行为；原先完全静默，这里计数并在读完后汇总成一条告警
			skips.add(rowNum, err)
			continue
		}

		// 将行数据转换为 map
		row := make(map[string]interface{})
		for i, col := range columns {
			// 处理指针类型，获取实际的值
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

func (p *PGSQLPlugin) findConfigByKey(key string) *Body {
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

func NewPGSQLPlugin() *PGSQLPlugin {
	return &PGSQLPlugin{
		Name: "pgsql_plugin",
	}
}

func (p *PGSQLPlugin) Init() error {
	snapshot := config.Snapshot()
	// 解析失败保留旧配置；解码错误可能包含密码原值，不可向上透传。
	var sqlConfigs []Body
	if err := snapshot.UnmarshalKey("plugins.pgsql", &sqlConfigs); err != nil {
		return fmt.Errorf("解析 PGSQL 配置出错: 请检查 plugins.pgsql 的配置结构和字段类型")
	}
	allowRemote := snapshot.GetBool("auth.pgsql.allow_remote")

	p.mu.Lock()
	p.Configs = sqlConfigs
	p.AllowRemote = allowRemote
	p.mu.Unlock()

	logger.Log1.
		WithField("插件名", p.Name).
		WithField("配置列表", maskedBodies(sqlConfigs)).
		WithField("允许远程配置", allowRemote).
		Info("插件已初始化")
	return nil
}

func (p *PGSQLPlugin) HandleMessage(ctx context.Context, df *v1.DFWrap) (*payload.DataFrameResponse, error) {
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

func (p *PGSQLPlugin) Close() error {
	// 关闭插件
	logger.Log1.WithField("plugin", p.Name).Info("插件已关闭")
	return nil
}
