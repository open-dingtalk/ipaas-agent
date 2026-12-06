package v1

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	mysql "github.com/go-sql-driver/mysql"

	"github.com/open-dingtalk/ipaas-agent/pkg/config"
	"github.com/open-dingtalk/ipaas-agent/pkg/logger"
)

// see com.dingtalk.open.connect.engine.support.utils.IPaaSAgentUtils.Body
type MySQLAgentProtocol struct {
	ConfigKey    string       `json:"configKey"`
	ConfigParams ConfigParams `json:"configParams"`
}

type ConfigParams struct {
	Sql string `json:"sql"`
}

type IPaaSAgentProtocol struct {
	Headers Headers `json:"headers"`
	Body    Body    `json:"body"`
}

type Headers struct {
	SpecVersion     string `json:"specVersion"`
	ConnectorCorpId string `json:"connectorCorpId"`
	Type            string `json:"type"`
	// connector property
	ConnectorId string `json:"connectorId"`
	ActionId    string `json:"actionId"`
}

type Body struct {
	HTTPRequest  HTTPRequest       `json:"httpRequest"`
	ConfigParams map[string]string `json:"configParams"`
	ConfigKey    string            `json:"configKey"`
}

type MySQLConfig struct {
	Addr      string `mapstructure:"addr,omitempty" json:"addr,omitempty" `
	Username  string `mapstructure:"username,omitempty" json:"username,omitempty" `
	Password  string `mapstructure:"password,omitempty" json:"password,omitempty" `
	Database  string `mapstructure:"database,omitempty" json:"database,omitempty" `
	ConfigKey string `mapstructure:"config_key,omitempty" json:"config_key,omitempty" `
}

// 测试缝：读到一半超时这类路径在真实数据库上无法稳定复现，单测替换它接入假驱动。
var sqlOpen = sql.Open

// HandleMySQLProxyRequest 执行协议 1.0 的 MySQL 查询。ctx 是本次回调的上下文，上游取消时查询随之取消。
func HandleMySQLProxyRequest(ctx context.Context, agentProtocol *IPaaSAgentProtocol) (interface{}, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if agentProtocol == nil {
		return nil, fmt.Errorf("v1 协议数据为空")
	}
	logger.Log1.Infof("handle mysql proxy request: configKey=%s", agentProtocol.Body.ConfigKey)
	mysqlProtocol := &MySQLAgentProtocol{
		ConfigKey:    agentProtocol.Body.ConfigKey,
		ConfigParams: ConfigParams{Sql: agentProtocol.Body.ConfigParams["sql"]},
	}

	mySqlConfig := findConfigByKey(mysqlProtocol.ConfigKey)
	if mySqlConfig == nil {
		// 此前这里返回 (nil, nil)，调用方拿到的是"成功、结果为 null"，配置键写错时无从发现
		logger.Log1.Errorf("mysql config %s not found", mysqlProtocol.ConfigKey)
		return nil, fmt.Errorf("未找到 MySQL 配置: %s", mysqlProtocol.ConfigKey)
	}
	cfg := mysql.NewConfig()
	cfg.User = mySqlConfig.Username
	cfg.Passwd = mySqlConfig.Password
	cfg.Net = "tcp"
	cfg.Addr = mySqlConfig.Addr
	cfg.DBName = mySqlConfig.Database
	db, err := sqlOpen("mysql", cfg.FormatDSN())
	if err != nil {
		// 单个坏配置不该让整个进程炸掉，这里只让本次调用失败
		logger.Log1.Errorf("open mysql error: %v", err)
		return nil, err
	}
	defer db.Close()
	// See "Important settings" section.
	db.SetConnMaxLifetime(time.Minute * 3)
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(10)

	// Query
	runSql := mysqlProtocol.ConfigParams.Sql
	// 建连、执行、读完结果集共用 timeout.db_ms 这一个期限
	queryCtx, cancelQuery := WithDBTimeout(ctx, config.GetTimeoutConfig().DBTimeout())
	defer cancelQuery()
	// 超时 / 取消统一成 LOCAL_AGENT_DB_* 稳定错误码，其余错误原样返回
	queryError := func(err error) error {
		logger.Log1.Errorf("mysql query error: %v", err)
		if ctxErr := DBContextError(queryCtx, err); ctxErr != nil {
			return ctxErr
		}
		return err
	}

	rows, err := db.QueryContext(queryCtx, runSql)
	if err != nil {
		return nil, queryError(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, queryError(err)
	}
	response := make([]map[string]interface{}, 0)
	for rows.Next() {
		values := make([]interface{}, len(columns))
		scanArgs := make([]interface{}, len(values))
		for i := range values {
			scanArgs[i] = &values[i]
		}
		err = rows.Scan(scanArgs...)
		if err != nil {
			return nil, queryError(err)
		}

		row := make(map[string]interface{})
		for i, col := range values {
			if value, ok := col.([]byte); ok {
				row[columns[i]] = string(value)
			} else {
				row[columns[i]] = col
			}
		}
		response = append(response, row)
	}
	// rows.Next() 返回 false 不代表读完：超时、连接中断同样会结束循环，只能靠循环后的 rows.Err() 区分。
	// 出错时已读到的行不返回——半截结果按成功回传，调用方会把它当成完整数据。
	if err := rows.Err(); err != nil {
		logger.Log1.Errorf("mysql rows read aborted after %d rows", len(response))
		return nil, queryError(err)
	}
	logger.Log1.Infof("mysql query result rows=%d", len(response))

	return response, nil
}

func findConfigByKey(key string) *MySQLConfig {
	snapshot := config.Snapshot()
	// 定义一个变量来存储 MySQL 配置
	var mysqlConfigs []MySQLConfig

	// 解码错误可能包含密码原值，日志仅记录安全诊断。
	if err := snapshot.UnmarshalKey("mysql", &mysqlConfigs); err != nil {
		logger.Log1.Error("解析 MySQL 配置出错: 请检查 mysql 的配置结构和字段类型")
	}
	// 打印 MySQL 配置
	for _, config := range mysqlConfigs {
		if config.ConfigKey == key {
			return &config
		}
	}
	return nil
}
