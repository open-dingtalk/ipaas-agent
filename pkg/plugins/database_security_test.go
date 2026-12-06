package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/microsoft/go-mssqldb/msdsn"
	"github.com/open-dingtalk/ipaas-agent/pkg/logger"
	go_ora "github.com/sijms/go-ora/v2"
	"github.com/sijms/go-ora/v2/configurations"
	"github.com/spf13/viper"
)

func captureDatabaseLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var output bytes.Buffer
	previous := logger.Log1.Out
	logger.Log1.SetOutput(&output)
	t.Cleanup(func() { logger.Log1.SetOutput(previous) })
	return &output
}

func TestDatabaseSafeDSNError(t *testing.T) {
	plain := errors.New("driver diagnostic")
	if safeDSNError(nil) != nil || safeDSNError(plain) != plain {
		t.Fatal("non-URL errors must be preserved")
	}
	parseErr := &url.Error{
		Op:  "parse",
		URL: "sqlserver://user:dsn-secret-marker@bad host",
		Err: url.InvalidHostError("host-secret-marker"),
	}
	for _, err := range []error{parseErr, fmt.Errorf("outer-secret-marker: %w", parseErr)} {
		safe := safeDSNError(err)
		var retained *url.Error
		if safe == nil || safe.Error() == "" || errors.As(safe, &retained) || strings.Contains(safe.Error(), "secret-marker") {
			t.Fatal("DSN parse error retained raw URL or nested input")
		}
	}
}

func TestDatabaseMalformedHostDoesNotExposeDSN(t *testing.T) {
	for _, tc := range []struct {
		name  string
		p     SQLExecutor
		parse func(*Body) error
	}{
		{"mssql", NewMSSQLPlugin(), func(b *Body) error {
			_, err := msdsn.Parse(mssqlDSN(b, ""))
			return err
		}},
		{"oracledb", NewOracleDBPlugin(), func(b *Body) error {
			_, err := configurations.ParseConfig(go_ora.BuildUrl(b.Host, int(b.Port), b.ServiceName, b.User, b.Password, nil))
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := captureDatabaseLogs(t)
			for _, host := range []string{"bad host-host-marker", "bad\x00host-host-marker"} {
				body := &Body{
					Host: host, Port: 1433, User: "user-marker", Password: "password-marker@:/?#%;=",
					Database: "database-marker", ServiceName: "service-marker", SQL: "SELECT 1",
				}
				before := *body
				// Prove these fixtures fail locally in the actual driver before executing anything.
				var rawURL *url.Error
				if err := tc.parse(body); err == nil || !errors.As(err, &rawURL) {
					t.Fatal("fixture must fail URL parsing before any network access")
				}
				db, err := tc.p.GetConnection(body)
				if db != nil {
					db.Close()
				}
				if err == nil || db != nil {
					t.Fatal("malformed URL must be rejected at the connection boundary")
				}
				result := tc.p.DoSQLExecute(context.Background(), body)
				if result == nil || result.Message == "" || result.Message == "success" || result.Result != nil {
					t.Fatal("malformed URL must return a safe error response")
				}
				response, marshalErr := json.Marshal(result)
				if marshalErr != nil {
					t.Fatal(marshalErr)
				}
				for _, text := range []string{err.Error(), string(response), output.String()} {
					for _, marker := range []string{"password-marker", "user-marker", "database-marker", "service-marker", "host-marker", "sqlserver://", "oracle://"} {
						if strings.Contains(text, marker) {
							t.Fatalf("DSN error exposed %s", marker)
						}
					}
				}
				if *body != before {
					t.Fatal("DSN error handling mutated the request")
				}
			}
		})
	}
}

type databaseConfigTestCase struct {
	name        string
	plugin      Plugin
	lookup      func(string) *Body
	configs     *[]Body
	allowRemote *bool
}

func databaseConfigTestCases() []databaseConfigTestCase {
	my, ms, pg, ora := NewMySQLPlugin(), NewMSSQLPlugin(), NewPGSQLPlugin(), NewOracleDBPlugin()
	return []databaseConfigTestCase{
		{"mysql", my, my.findConfigByKey, &my.Configs, &my.AllowRemote},
		{"mssql", ms, ms.findConfigByKey, &ms.Configs, &ms.AllowRemote},
		{"pgsql", pg, pg.findConfigByKey, &pg.Configs, &pg.AllowRemote},
		{"oracledb", ora, ora.findConfigByKey, &ora.Configs, &ora.AllowRemote},
	}
}

func TestDatabaseInitAndLookupLogsExcludeSQLAndCredentials(t *testing.T) {
	for _, tc := range databaseConfigTestCases() {
		t.Run(tc.name, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)
			output := captureDatabaseLogs(t)
			const statement = "ALTER USER example IDENTIFIED BY 'sql-secret-marker'"
			viper.Set("plugins."+tc.name, []map[string]interface{}{{
				"config_key": "local", "host": "db", "port": 1433,
				"password": "password-secret-marker", "connection_str": "connection-secret-marker", "sql": statement,
			}})
			if err := tc.plugin.Init(); err != nil {
				t.Fatal(err)
			}
			before := append([]Body(nil), (*tc.configs)...)
			found := tc.lookup("local")
			if found == nil || found.SQL != statement || found.Password != "password-secret-marker" || found.ConnString != "connection-secret-marker" {
				t.Fatal("logging must not alter the usable configuration")
			}
			if !reflect.DeepEqual(*tc.configs, before) {
				t.Fatal("lookup changed the stored configuration")
			}
			if output.Len() == 0 || !strings.Contains(output.String(), "******") {
				t.Fatal("expected masked initialization and lookup logs")
			}
			for _, marker := range []string{"password-secret-marker", "connection-secret-marker", "sql-secret-marker", "ALTER USER"} {
				if strings.Contains(output.String(), marker) {
					t.Fatalf("configuration log exposed %s", marker)
				}
			}
		})
	}
}

func TestDatabaseInitInvalidValuesKeepOldConfigWithoutSecrets(t *testing.T) {
	for _, tc := range databaseConfigTestCases() {
		t.Run(tc.name, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)
			output := captureDatabaseLogs(t)
			key, authKey := "plugins."+tc.name, "auth."+tc.name+".allow_remote"
			viper.Set(key, validMySQLConfig())
			viper.Set(authKey, true)
			if err := tc.plugin.Init(); err != nil {
				t.Fatal(err)
			}
			before := append([]Body(nil), (*tc.configs)...)
			if len(before) != 1 || !*tc.allowRemote {
				t.Fatal("initial configuration was not loaded")
			}
			manager := NewPluginManager()
			manager.RegisterPlugin(tc.name, tc.plugin)
			const marker = "invalid-secret-marker"
			for _, invalid := range []struct {
				name  string
				value interface{}
			}{
				{"password", []map[string]interface{}{{"config_key": "new", "password": []string{marker}}}},
				{"password-map", []map[string]interface{}{{"password": map[string]interface{}{"nested": marker}}}},
				{"connection_str", []map[string]interface{}{{"connection_str": []string{marker}}}},
				{"sql", []map[string]interface{}{{"sql": []string{marker}}}},
				{"port", []map[string]interface{}{{"port": marker}}},
				{"root", marker},
			} {
				t.Run(invalid.name, func(t *testing.T) {
					output.Reset()
					viper.Set(key, invalid.value)
					viper.Set(authKey, false)
					err := manager.ReloadConfig()
					if err == nil {
						t.Fatal("invalid configuration must be rejected")
					}
					if !strings.Contains(err.Error(), key) || strings.Contains(err.Error(), marker) || strings.Contains(output.String(), marker) {
						t.Fatal("reload diagnostic must identify the config key without raw values")
					}
					if !reflect.DeepEqual(*tc.configs, before) || !*tc.allowRemote {
						t.Fatal("failed Init must preserve both the old configuration and authorization flag")
					}
				})
			}
		})
	}
}

func TestDatabaseInitSnapshotDefaultsAndEnvironment(t *testing.T) {
	for _, tc := range databaseConfigTestCases() {
		t.Run(tc.name, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)
			captureDatabaseLogs(t)
			key := "auth." + tc.name + ".allow_remote"
			viper.SetDefault("plugins."+tc.name, validMySQLConfig())
			viper.SetDefault(key, true)
			if err := viper.BindEnv(key, "DATABASE_TEST_ALLOW_REMOTE"); err != nil {
				t.Fatal(err)
			}
			for _, allowed := range []bool{false, true} {
				t.Setenv("DATABASE_TEST_ALLOW_REMOTE", fmt.Sprint(allowed))
				if err := tc.plugin.Init(); err != nil {
					t.Fatal(err)
				}
				if len(*tc.configs) != 1 || (*tc.configs)[0].ConfigKey != "k1" || *tc.allowRemote != allowed {
					t.Fatal("Init must read defaults and current environment values from its snapshot")
				}
			}
		})
	}
}
