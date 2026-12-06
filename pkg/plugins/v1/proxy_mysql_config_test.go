package v1

import (
	"bytes"
	"strings"
	"testing"

	"github.com/open-dingtalk/ipaas-agent/pkg/logger"
	"github.com/spf13/viper"
)

func TestLegacyMySQLConfigSnapshotLookup(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.SetDefault("mysql", []map[string]interface{}{{
		"config_key": "local", "addr": "db:3306", "username": "user", "password": "password-marker", "database": "example",
	}})
	found := findConfigByKey("local")
	if found == nil || found.Addr != "db:3306" || found.Username != "user" || found.Password != "password-marker" || found.Database != "example" {
		t.Fatal("legacy lookup must preserve configuration defaults")
	}
	found.Password = "changed"
	if again := findConfigByKey("local"); again == nil || again.Password != "password-marker" {
		t.Fatal("mutating a lookup result must not affect subsequent snapshots")
	}
	viper.Set("mysql", []map[string]interface{}{{"config_key": "new", "addr": "new-db:3306"}})
	if findConfigByKey("local") != nil {
		t.Fatal("lookup must read a fresh snapshot")
	}
	if latest := findConfigByKey("new"); latest == nil || latest.Addr != "new-db:3306" {
		t.Fatal("lookup did not see the updated configuration")
	}
}

func TestLegacyMySQLConfigDecodeErrorLogDoesNotExposeSecrets(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	var output bytes.Buffer
	previous := logger.Log1.Out
	logger.Log1.SetOutput(&output)
	t.Cleanup(func() { logger.Log1.SetOutput(previous) })
	viper.Set("mysql", []map[string]interface{}{{"password": []string{"invalid-password-marker"}}})
	findConfigByKey("missing")
	if output.Len() == 0 || strings.Contains(output.String(), "invalid-password-marker") {
		t.Fatal("legacy configuration diagnostic must not include invalid password values")
	}
}
