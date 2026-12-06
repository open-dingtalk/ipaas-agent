package plugins

import (
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"

	mysql "github.com/go-sql-driver/mysql"
	"github.com/microsoft/go-mssqldb/msdsn"
	"github.com/spf13/viper"
)

func TestMySQLDSNRoundtripSpecialChars(t *testing.T) {
	body := &Body{
		Host:     "db.internal.example",
		Port:     3306,
		User:     "u@ser",
		Password: "p@ss:word/x=",
		Database: "db1",
	}
	dsn := mysqlDSN(body)
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("ParseDSN(%q) error: %v", dsn, err)
	}
	if cfg.User != body.User || cfg.Passwd != body.Password || cfg.DBName != body.Database {
		t.Fatalf("roundtrip mismatch: user=%q passwd=%q db=%q", cfg.User, cfg.Passwd, cfg.DBName)
	}
	if cfg.Net != "tcp" || cfg.Addr != "db.internal.example:3306" {
		t.Fatalf("addr mismatch: net=%q addr=%q", cfg.Net, cfg.Addr)
	}
}

func TestMSSQLDSNRoundtripSpecialChars(t *testing.T) {
	body := &Body{
		Host:     "mssql.internal.example",
		Port:     1433,
		User:     "sa;user",
		Password: "p;a=s s/@x",
		Database: "db name",
	}
	dsn := mssqlDSN(body, "")
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("url.Parse(%q) error: %v", dsn, err)
	}
	if u.Scheme != "sqlserver" {
		t.Fatalf("scheme = %q", u.Scheme)
	}
	if u.User.Username() != body.User {
		t.Fatalf("user = %q", u.User.Username())
	}
	if pw, _ := u.User.Password(); pw != body.Password {
		t.Fatalf("password = %q", pw)
	}
	if u.Host != "mssql.internal.example:1433" {
		t.Fatalf("host = %q", u.Host)
	}
	if got := u.Query().Get("database"); got != body.Database {
		t.Fatalf("database = %q", got)
	}
	cfg, err := msdsn.Parse(dsn)
	if err != nil {
		t.Fatalf("driver DSN parse failed: %v", err)
	}
	if cfg.User != body.User || cfg.Password != body.Password || cfg.Database != body.Database || cfg.Host != body.Host || cfg.Port != uint64(body.Port) {
		t.Fatal("driver DSN roundtrip changed connection parameters")
	}
}

func TestMSSQLDSNNamedInstanceLegacyEquivalent(t *testing.T) {
	for _, host := range []string{`db\SQLEXPRESS`, `db\sqlExpress`, `2001:db8::1\SQLEXPRESS`, "db"} {
		for _, port := range []FlexInt{0, 1433, 15433} {
			t.Run(fmt.Sprintf("%s:%d", host, port), func(t *testing.T) {
				body := &Body{Host: host, Port: port, User: "sa", Password: "password-marker", Database: "example"}
				legacy := fmt.Sprintf("server=%s;port=%d;user id=%s;password=%s;database=%s", body.Host, body.Port, body.User, body.Password, body.Database)
				before, err := msdsn.Parse(legacy)
				if err != nil {
					t.Fatalf("legacy fixture parse failed: %v", err)
				}
				after, err := msdsn.Parse(mssqlDSN(body, ""))
				if err != nil {
					t.Fatalf("named instance parse failed: %v", err)
				}
				if after.Host != before.Host || after.Instance != before.Instance || after.Port != before.Port || after.User != before.User || after.Password != before.Password || after.Database != before.Database {
					t.Fatal("named instance DSN changed legacy connection parameters")
				}
			})
		}
	}
}

// host 字段里的 ADO 写法（协议前缀、",端口"、首尾空格）必须和旧版连接串解析出同样的目标。
// 旧版是 "server=<host>;port=<port>;..."，这些写法都能解析；改成 URL 形态后一度被当成字面主机名。
func TestMSSQLDSNADOHostFormsLegacyEquivalent(t *testing.T) {
	hosts := []string{
		"10.0.0.1,1433",
		"tcp:10.0.0.1",
		"tcp:10.0.0.1,1500",
		" 10.0.0.1 ",
		`tcp:db\SQLEXPRESS`,
		`db\SQLEXPRESS,1500`,
		"admin:10.0.0.1",
	}
	for _, host := range hosts {
		for _, port := range []FlexInt{0, 1433, 15433} {
			t.Run(fmt.Sprintf("%q:%d", host, port), func(t *testing.T) {
				body := &Body{Host: host, Port: port, User: "sa", Password: "password-marker", Database: "example"}
				legacy := fmt.Sprintf("server=%s;port=%d;user id=%s;password=%s;database=%s", body.Host, body.Port, body.User, body.Password, body.Database)
				before, legacyErr := msdsn.Parse(legacy)
				after, err := msdsn.Parse(mssqlDSN(body, ""))
				if (legacyErr == nil) != (err == nil) {
					t.Fatalf("新旧连接串的可解析性不一致: legacy=%v new=%v", legacyErr, err)
				}
				if err != nil {
					return
				}
				if after.Host != before.Host || after.Instance != before.Instance || after.Port != before.Port ||
					!reflect.DeepEqual(after.Protocols, before.Protocols) ||
					after.User != before.User || after.Password != before.Password || after.Database != before.Database {
					t.Fatalf("host=%q 解析结果与旧连接串不一致:\n旧 host=%q instance=%q port=%d protocols=%v\n新 host=%q instance=%q port=%d protocols=%v",
						host, before.Host, before.Instance, before.Port, before.Protocols,
						after.Host, after.Instance, after.Port, after.Protocols)
				}
			})
		}
	}
}

func TestMSSQLDSNNamedInstanceSpecialChars(t *testing.T) {
	for _, host := range []string{`db\SQLEXPRESS`, `2001:db8::1\SQLEXPRESS`, `[2001:db8::1]\SQLEXPRESS`} {
		t.Run(host, func(t *testing.T) {
			body := &Body{Host: host, Port: 1433, User: `DOMAIN\sa;user`, Password: `p;a=s s/@x?#%\`, Database: `db name;password=injected&encrypt=disable/?#%`}
			dsn := mssqlDSN(body, "")
			u, err := url.Parse(dsn)
			if err != nil {
				t.Fatalf("URL parse failed: %v", err)
			}
			if u.Path != "/SQLEXPRESS" || strings.Contains(u.Host, `\`) || len(u.Query()) != 1 {
				t.Fatal("instance must be in the URL path and database must remain a single parameter")
			}
			cfg, err := msdsn.Parse(dsn)
			if err != nil {
				t.Fatalf("driver DSN parse failed: %v", err)
			}
			wantHost, _, _ := strings.Cut(host, `\`)
			wantHost = strings.Trim(wantHost, "[]")
			if cfg.Host != wantHost || cfg.Instance != "SQLEXPRESS" || cfg.Port != 1433 || cfg.User != body.User || cfg.Password != body.Password || cfg.Database != body.Database {
				t.Fatal("named instance roundtrip changed connection parameters")
			}
		})
	}
}

func TestMSSQLDSNLessCommonParameters(t *testing.T) {
	body := &Body{Host: "db", Port: 1433, User: "sa", Password: "p", Database: "example"}
	dsn := mssqlDSN(body, "encrypt=false;trustServerCertificate=true;")
	cfg, err := msdsn.Parse(dsn)
	if err != nil {
		t.Fatalf("driver DSN parse failed: %v", err)
	}
	if cfg.Encryption != msdsn.EncryptionOff {
		t.Fatalf("encrypt not applied: %v", cfg.Encryption)
	}
	if cfg.TLSConfig == nil || !cfg.TLSConfig.InsecureSkipVerify {
		t.Fatal("trustServerCertificate not applied")
	}
	disabled, err := msdsn.Parse(mssqlDSN(body, "encrypt=disable"))
	if err != nil {
		t.Fatalf("encrypt=disable parse failed: %v", err)
	}
	if disabled.Encryption != msdsn.EncryptionDisabled {
		t.Fatalf("encrypt=disable not applied: %v", disabled.Encryption)
	}
	if cfg.Database != body.Database || cfg.User != body.User || cfg.Password != body.Password {
		t.Fatal("less common parameters must not disturb credentials/database")
	}
	// 空串、空段与无键段应被忽略，不改变基础 DSN
	if got := mssqlDSN(body, ";;bad-segment;=v"); got != mssqlDSN(body, "") {
		t.Fatal("empty or malformed segments must be ignored")
	}
	// 值两侧空格应被去除（旧 ADO 形态 trim 值，URL 形态不 trim 会导致解析失败）
	spaced, err := msdsn.Parse(mssqlDSN(body, "encrypt= false ;trustServerCertificate= true "))
	if err != nil {
		t.Fatalf("spaced values parse failed: %v", err)
	}
	if spaced.Encryption != msdsn.EncryptionOff || spaced.TLSConfig == nil || !spaced.TLSConfig.InsecureSkipVerify {
		t.Fatal("spaced values must be trimmed before driver parse")
	}
	// 大小写变体重复键必须确定性地后者覆盖（msdsn URL 路径按 map 遍历，键需先统一小写）
	cased, err := msdsn.Parse(mssqlDSN(body, "Encrypt=true;encrypt=false"))
	if err != nil {
		t.Fatalf("case-variant keys parse failed: %v", err)
	}
	if cased.Encryption != msdsn.EncryptionOff {
		t.Fatalf("case-variant duplicate key winner is not deterministic: %v", cased.Encryption)
	}
	// ADO 同义键应映射到规范键；server 的 "协议:host,port" 形态需拆到 host/port
	syn, err := msdsn.Parse(mssqlDSN(body, "uid=u2;initial catalog=d2;data source=tcp:otherhost,1500"))
	if err != nil {
		t.Fatalf("ADO synonyms parse failed: %v", err)
	}
	if syn.User != "u2" || syn.Database != "d2" || syn.Host != "otherhost" || syn.Port != 1500 {
		t.Fatalf("ADO synonyms not applied: user=%q db=%q host=%q port=%d", syn.User, syn.Database, syn.Host, syn.Port)
	}
}

func TestDSNIPv6BracketNormalization(t *testing.T) {
	for _, host := range []string{"::1", "[::1]"} {
		body := &Body{Host: host, Port: 3306, User: "u", Password: "p", Database: "d"}
		cfg, err := mysql.ParseDSN(mysqlDSN(body))
		if err != nil {
			t.Fatalf("host=%q ParseDSN error: %v", host, err)
		}
		if cfg.Addr != "[::1]:3306" {
			t.Fatalf("host=%q mysql addr=%q, want [::1]:3306", host, cfg.Addr)
		}
		mbody := &Body{Host: host, Port: 1433, User: "u", Password: "p", Database: "d"}
		u, err := url.Parse(mssqlDSN(mbody, ""))
		if err != nil {
			t.Fatalf("host=%q url.Parse error: %v", host, err)
		}
		if u.Host != "[::1]:1433" {
			t.Fatalf("host=%q mssql host=%q, want [::1]:1433", host, u.Host)
		}
	}
}

func TestPGQuoteEscaping(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"simple", "'simple'"},
		{"", "''"},
		{`a'b`, `'a\'b'`},
		{`a\b`, `'a\\b'`},
		{`a\'b`, `'a\\\'b'`},
		{"a b", "'a b'"},
	}
	for _, c := range cases {
		if got := pgQuote(c.in); got != c.want {
			t.Errorf("pgQuote(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestBodyMasked(t *testing.T) {
	orig := Body{
		Host:        "h",
		Port:        1433,
		User:        "u",
		Password:    "secret",
		Database:    "d",
		SQL:         "ALTER USER example IDENTIFIED BY 'sql-secret-marker'",
		ServiceName: "svc",
		SID:         "sid",
		Address:     "h:1433",
		ConnString:  "secret-conn",
		ConfigKey:   "k1",
	}
	before := orig
	want := orig
	want.Password = "******"
	want.ConnString = "******"
	want.SQL = ""
	masked := orig.Masked()
	if masked != want {
		t.Fatal("Masked must retain only allowlisted metadata and masked credentials, without SQL")
	}
	bodies := []Body{orig}
	if got := maskedBodies(bodies); !reflect.DeepEqual(got, []Body{want}) {
		t.Fatal("maskedBodies must apply the same logging whitelist")
	}
	if orig != before || bodies[0] != before {
		t.Fatal("masking must not mutate the original Body or slice")
	}
	data, err := json.Marshal(masked)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"sql"`) || strings.Contains(string(data), "secret") {
		t.Fatal("serialized log body contains SQL or credentials")
	}
	empty := Body{Host: "h"}.Masked()
	if empty.Password != "" || empty.ConnString != "" {
		t.Fatalf("empty secrets should stay empty: %+v", empty)
	}
}

func setMySQLConfigs(t *testing.T, value interface{}) {
	t.Helper()
	viper.Set("plugins.mysql", value)
	t.Cleanup(func() { viper.Set("plugins.mysql", nil) })
}

func validMySQLConfig() []map[string]interface{} {
	return []map[string]interface{}{
		{"host": "h1", "port": 3306, "user": "u1", "password": "p1", "config_key": "k1"},
	}
}

func TestMySQLInitFailureKeepsOldConfig(t *testing.T) {
	setMySQLConfigs(t, validMySQLConfig())
	p := NewMySQLPlugin()
	if err := p.Init(); err != nil {
		t.Fatalf("first Init: %v", err)
	}
	if len(p.Configs) != 1 || p.Configs[0].ConfigKey != "k1" {
		t.Fatalf("unexpected configs: %+v", p.Configs)
	}

	viper.Set("plugins.mysql", "not-a-list")
	if err := p.Init(); err == nil {
		t.Fatal("expected Init error for invalid config")
	}
	if len(p.Configs) != 1 || p.Configs[0].ConfigKey != "k1" {
		t.Fatalf("old config lost after failed Init: %+v", p.Configs)
	}
}

func TestReloadConfigKeepsOldOnFailure(t *testing.T) {
	setMySQLConfigs(t, validMySQLConfig())
	p := NewMySQLPlugin()
	pm := NewPluginManager()
	pm.RegisterPlugin(p.Name, p)

	if err := pm.ReloadConfig(); err != nil {
		t.Fatalf("first reload: %v", err)
	}
	viper.Set("plugins.mysql", 12345)
	if err := pm.ReloadConfig(); err == nil {
		t.Fatal("expected reload error for invalid config")
	}
	if len(p.Configs) != 1 || p.Configs[0].ConfigKey != "k1" {
		t.Fatalf("old config lost after failed reload: %+v", p.Configs)
	}
}

func TestGetPluginLockedLookup(t *testing.T) {
	pm := NewPluginManager()
	p := NewMySQLPlugin()
	pm.RegisterPlugin(p.Name, p)
	got, ok := pm.GetPlugin(p.Name)
	if !ok || got != p {
		t.Fatalf("GetPlugin(%q) = %v, %v", p.Name, got, ok)
	}
	if _, ok := pm.GetPlugin("missing"); ok {
		t.Fatal("missing plugin should not be found")
	}
}

func TestMySQLConcurrentInitAndLookup(t *testing.T) {
	setMySQLConfigs(t, validMySQLConfig())
	p := NewMySQLPlugin()
	if err := p.Init(); err != nil {
		t.Fatal(err)
	}
	pm := NewPluginManager()
	pm.RegisterPlugin(p.Name, p)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = p.Init()
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = p.findConfigByKey("k1")
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				pm.GetPlugin(p.Name)
			}
		}()
	}
	wg.Wait()
}
