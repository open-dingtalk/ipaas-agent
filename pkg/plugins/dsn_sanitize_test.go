package plugins_test

import (
	"context"
	"testing"

	plugin "github.com/open-dingtalk/ipaas-agent/pkg/plugins"
	"github.com/stretchr/testify/require"
)

// DSN 解析边界对所有错误统一脱敏：响应与错误里不得出现用户凭据。
func TestGetConnectionParseErrorSanitized(t *testing.T) {
	const secret = "sup3r-secret-pass"
	cases := []struct {
		name string
		p    plugin.SQLExecutor
		body *plugin.Body
	}{
		// 端口越界触发驱动 URL/DSN 解析错误
		{"mssql", &plugin.MSSQLPlugin{}, &plugin.Body{Host: "127.0.0.1", Port: 99999, User: "u", Password: secret}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db, err := c.p.GetConnection(c.body)
			require.Nil(t, db)
			require.ErrorIs(t, err, plugin.ErrConnParamsInvalid)
			require.NotContains(t, err.Error(), secret)

			qr := c.p.DoSQLExecute(context.Background(), c.body)
			require.NotNil(t, qr)
			require.Equal(t, plugin.ErrConnParamsInvalid.Error(), qr.Message)
			require.NotContains(t, qr.Message, secret)
		})
	}
}

// 合法连接参数不受脱敏影响：sql.Open 只做解析不建连，应正常返回句柄。
func TestGetConnectionValidParamsStillOpens(t *testing.T) {
	p := &plugin.MSSQLPlugin{}
	db, err := p.GetConnection(&plugin.Body{Host: "127.0.0.1", Port: 1433, User: "u", Password: "p", Database: "d"})
	require.NoError(t, err)
	require.NotNil(t, db)
	db.Close()
}
