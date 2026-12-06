package plugins

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	mysql "github.com/go-sql-driver/mysql"

	"github.com/open-dingtalk/dingtalk-stream-sdk-go/payload"
	"github.com/open-dingtalk/ipaas-agent/pkg/config"
	"github.com/open-dingtalk/ipaas-agent/pkg/logger"
	v1 "github.com/open-dingtalk/ipaas-agent/pkg/plugins/v1"
)

// MYSQLPlugin 结构体定义 MySQL 插件
type MySQLPlugin struct {
	Name         string
	AllowRemote  bool
	ValueAsBytes bool
	Configs      []Body
	mu           sync.RWMutex
}

// dbAddr 归一化已带方括号的 IPv6 主机，避免 JoinHostPort 再包一层产生 [[::1]]:port。
func dbAddr(host string, port int) string {
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func mysqlDSN(body *Body) string {
	cfg := mysql.NewConfig()
	cfg.User = body.User
	cfg.Passwd = body.Password
	cfg.Net = "tcp"
	cfg.Addr = dbAddr(body.Host, int(body.Port))
	cfg.DBName = body.Database
	return cfg.FormatDSN()
}

// getConnection 创建数据库连接
func (p *MySQLPlugin) GetConnection(body *Body) (*sql.DB, error) {
	return openDB("mysql", mysqlDSN(body), body)
}

// doMySQLExecute 执行MySQL查询
func (p *MySQLPlugin) DoSQLExecute(ctx context.Context, body *Body) (qr *QueryResult) {
	startTime := time.Now()
	defer func() {
		if qr != nil && qr.Message != "success" {
			logger.Log1.WithField("cost", time.Since(startTime).String()).Errorf("SQL查询结束")
		} else {
			logger.Log1.WithField("cost", time.Since(startTime).String()).Infof("SQL查询结束")
		}
	}()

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
	// 建连、执行、读完结果集共用一个期限，避免慢查询把这次回调一直挂住。
	// 注意：到期后 MySQL 驱动只关闭本地连接，服务端的语句会继续执行到结束（驱动不发 KILL QUERY）。
	queryCtx, cancelQuery := newQueryContext(ctx)
	defer cancelQuery()

	rows, err := db.QueryContext(queryCtx, body.SQL)
	if err != nil {
		return queryFailure(queryCtx, "执行SQL查询失败", err, body)
	}
	defer rows.Close()

	// 获取列名
	columns, err := rows.Columns()
	if err != nil {
		return queryFailure(queryCtx, "获取列名失败", err, body)
	}

	p.mu.RLock()
	valueAsBytes := p.ValueAsBytes
	p.mu.RUnlock()

	// 准备结果集
	var result []map[string]interface{}
	var skips scanSkips
	rowNum := 0

	// 扫描每一行
	for rows.Next() {
		rowNum++
		// 创建一个切片，用于存储一行的值
		values := make([]interface{}, len(columns))
		for i := range values {
			values[i] = new(interface{})
		}

		if err := rows.Scan(values...); err != nil {
			skips.add(rowNum, err)
			continue
		}

		// 将行数据转换为map
		row := make(map[string]interface{})
		for i, col := range columns {
			val := values[i].(*interface{})
			switch v := (*val).(type) {
			// 驱动把文本、日期等类型都以 []byte 返回，默认转成字符串
			case []byte:
				if valueAsBytes {
					row[col] = v
				} else {
					row[col] = string(v)
				}
			default:
				row[col] = v
			}
		}
		result = append(result, row)
	}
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

func (p *MySQLPlugin) findConfigByKey(key string) *Body {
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

func NewMySQLPlugin() *MySQLPlugin {
	return &MySQLPlugin{
		Name: "mysql_plugin",
	}
}

func (p *MySQLPlugin) Init() error {
	snapshot := config.Snapshot()
	// 解析失败保留旧配置；解码错误可能包含密码原值，不可向上透传。
	var mysqlConfigs []Body
	if err := snapshot.UnmarshalKey("plugins.mysql", &mysqlConfigs); err != nil {
		return fmt.Errorf("解析 MySQL 配置出错: 请检查 plugins.mysql 的配置结构和字段类型")
	}
	allowRemote := snapshot.GetBool("auth.mysql.allow_remote")

	p.mu.Lock()
	p.Configs = mysqlConfigs
	p.AllowRemote = allowRemote
	valueAsBytes := p.ValueAsBytes
	p.mu.Unlock()

	logger.Log1.
		WithField("插件名", p.Name).
		WithField("配置列表", maskedBodies(mysqlConfigs)).
		WithField("允许远程配置", allowRemote).
		WithField("以二进制作为结果", valueAsBytes).
		Info("插件已初始化")
	return nil
}

func (p *MySQLPlugin) HandleMessage(ctx context.Context, df *v1.DFWrap) (*payload.DataFrameResponse, error) {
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

func (p *MySQLPlugin) Close() error {
	// 关闭插件
	logger.Log1.WithField("plugin", p.Name).Info("插件已关闭")
	return nil
}
