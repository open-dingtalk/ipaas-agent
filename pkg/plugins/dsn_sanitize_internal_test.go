package plugins

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// openDB 对解析即失败的驱动统一返回固定诊断，原始错误文本（可能含凭据）不外泄。
// 惰性解析的驱动（sqlserver/oracle）由 GetConnection 前置解析或 scrubCredential 兜底覆盖。
func TestOpenDBSanitizesParseErrors(t *testing.T) {
	const secret = "sup3r-secret-pass"
	cases := []struct{ driver, dsn string }{
		{"mysql", "u:" + secret + "@tcp(127.0.0.1:3306)"}, // 缺少 / 分隔库名
	}
	for _, c := range cases {
		t.Run(c.driver, func(t *testing.T) {
			db, err := openDB(c.driver, c.dsn, &Body{Password: secret})
			require.Nil(t, db)
			require.ErrorIs(t, err, ErrConnParamsInvalid)
			require.NotContains(t, err.Error(), secret)
		})
	}
}

// scrubCredential：凡错误文本包含密码或连接串，一律替换为固定文案（不是"连接参数无效"——
// 命中的多半是鉴权/建连这类运行期错误）；无关错误原样保留。
func TestScrubCredential(t *testing.T) {
	const secret = "sup3r-secret-pass"
	body := &Body{Password: secret, ConnString: "oracle://u:" + secret + "@host:1521/svc"}

	require.Equal(t, credentialScrubbedMessage,
		scrubCredential("dial failed: auth for "+secret+" rejected", body))
	require.Equal(t, credentialScrubbedMessage,
		scrubCredential("cannot parse "+body.ConnString, body))
	require.Equal(t, "syntax error near SELECT",
		scrubCredential("syntax error near SELECT", body))
	require.Equal(t, "some error", scrubCredential("some error", nil))
	require.Equal(t, "some error", scrubCredential("some error", &Body{}))
}

// 本地日志只打码凭据、保留原因；与回传侧的整条替换是有意的分工。
func TestMaskCredentialForLog(t *testing.T) {
	const secret = "sup3r-secret-pass"
	body := &Body{Password: secret, ConnString: "oracle://u:" + secret + "@host:1521/svc"}

	require.Equal(t, "dial failed: auth for ****** rejected",
		maskCredentialForLog("dial failed: auth for "+secret+" rejected", body))
	require.Equal(t, "cannot parse ******",
		maskCredentialForLog("cannot parse "+body.ConnString, body))
	require.Equal(t, "syntax error near SELECT",
		maskCredentialForLog("syntax error near SELECT", body))
	require.Equal(t, "some error", maskCredentialForLog("some error", nil))
	require.Equal(t, "some error", maskCredentialForLog("some error", &Body{}))

	// URL 转义形态同样要打码
	encoded := &Body{Password: "p@ss:w/rd?x"}
	require.Equal(t, "login error: password ****** rejected",
		maskCredentialForLog("login error: password p%40ss%3Aw%2Frd%3Fx rejected", encoded))

	// 密码是常见词时回传侧会整条替换，本地日志仍能看到原因
	common := &Body{Password: "root"}
	const driverErr = `pq: password authentication failed for user "root"`
	require.Equal(t, credentialScrubbedMessage, scrubCredential(driverErr, common))
	require.Equal(t, `pq: password authentication failed for user "******"`, maskCredentialForLog(driverErr, common))
}

// 特殊字符密码在 DSN 构造时被 URL 转义（p@ss → p%40ss），驱动回显编码形态也必须命中脱敏。
func TestScrubCredentialURLEncodedSecrets(t *testing.T) {
	body := &Body{Password: "p@ss:w/rd?x", ConnString: "sqlserver://u:p%40ss%3Aw%2Frd%3Fx@host:1433"}

	require.Equal(t, credentialScrubbedMessage,
		scrubCredential("query failed for sqlserver://u:p%40ss%3Aw%2Frd%3Fx@host:1433", body))
	require.Equal(t, credentialScrubbedMessage,
		scrubCredential("login error: password p%40ss%3Aw%2Frd%3Fx rejected", body))
	require.Equal(t, credentialScrubbedMessage,
		scrubCredential("cannot parse "+body.ConnString, body))
	require.Equal(t, "syntax error near SELECT",
		scrubCredential("syntax error near SELECT", body))
}
