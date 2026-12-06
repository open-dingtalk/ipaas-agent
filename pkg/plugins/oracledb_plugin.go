package plugins

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"reflect"
	"strconv"
	"sync"
	"time"

	"github.com/open-dingtalk/dingtalk-stream-sdk-go/payload"
	"github.com/open-dingtalk/ipaas-agent/pkg/config"
	"github.com/open-dingtalk/ipaas-agent/pkg/logger"
	v1 "github.com/open-dingtalk/ipaas-agent/pkg/plugins/v1"
	go_ora "github.com/sijms/go-ora/v2"
)

type OracleDBPlugin struct {
	Name        string
	AllowRemote bool
	Configs     []Body
	mu          sync.RWMutex
}

// oracleDSN 生成 go-ora 的连接 URL，并把 timeout.db_ms 作为驱动级读写期限（TIMEOUT，单位秒）带上。
//
// 必须显式给：QueryContext 的 ctx 只覆盖"建连 + 发出语句 + 拿到首批结果"，rows.Next() 向服务端
// 取后续批次时驱动不再看 ctx，只按会话的 TIMEOUT 给每次网络读写设期限；而 TIMEOUT 的默认值是
// 10 分钟，结果集较大又遇到链路卡住时，这次回调会远远超过 timeout.db_ms 才返回。
// 取整规则与 PG 的 connect_timeout 相同：向上取整到秒，至少 1 秒（0 在驱动里表示不设期限）。
func oracleDSN(body *Body, timeout time.Duration) string {
	urlOptions := map[string]string{
		"TIMEOUT": strconv.Itoa(pgConnectTimeoutSeconds(timeout)),
	}
	if body.SID != "" {
		urlOptions["SID"] = body.SID
	}
	return go_ora.BuildUrl(
		body.Host, int(body.Port), body.ServiceName, body.User, body.Password, urlOptions,
	)
}

func (p *OracleDBPlugin) GetConnection(body *Body) (*sql.DB, error) {
	connString := oracleDSN(body, config.GetTimeoutConfig().DBTimeout())
	// Oracle 驱动延迟到首次查询才解析 URL；提前检查，避免把完整 DSN 返回给调用方。
	if _, err := url.Parse(connString); err != nil {
		return nil, safeDSNError(err)
	}

	return openDB("oracle", connString, body)
}

// doSQLExecute 执行SQL查询
func (p *OracleDBPlugin) DoSQLExecute(ctx context.Context, body *Body) (qr *QueryResult) {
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
		return queryFailure(queryCtx, "执行SQL失败", err, body)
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

func (p *OracleDBPlugin) findConfigByKey(key string) *Body {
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

func NewOracleDBPlugin() *OracleDBPlugin {
	return &OracleDBPlugin{
		Name: "oracledb_plugin",
	}
}

func (p *OracleDBPlugin) Init() error {
	snapshot := config.Snapshot()
	// 解析失败保留旧配置；解码错误可能包含密码原值，不可向上透传。
	var sqlConfigs []Body
	if err := snapshot.UnmarshalKey("plugins.oracledb", &sqlConfigs); err != nil {
		return fmt.Errorf("解析 oracle 数据库配置出错: 请检查 plugins.oracledb 的配置结构和字段类型")
	}
	allowRemote := snapshot.GetBool("auth.oracledb.allow_remote")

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

func (p *OracleDBPlugin) HandleMessage(ctx context.Context, df *v1.DFWrap) (*payload.DataFrameResponse, error) {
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

func (p *OracleDBPlugin) Close() error {
	// 关闭插件
	logger.Log1.WithField("plugin", p.Name).Info("插件已关闭")
	return nil
}
