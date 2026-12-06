package plugins

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/open-dingtalk/dingtalk-stream-sdk-go/payload"
	"github.com/open-dingtalk/ipaas-agent/pkg/config"
	v1 "github.com/open-dingtalk/ipaas-agent/pkg/plugins/v1"
	"github.com/spf13/viper"
)

func resetPluginManagerConfig(t *testing.T) {
	t.Helper()
	viper.Reset()
	if err := v1.ReloadHTTPPolicy(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		viper.Reset()
		if err := v1.ReloadHTTPPolicy(); err != nil {
			t.Error(err)
		}
	})
}

func TestLoadPluginsSkipsFailedInit(t *testing.T) {
	resetPluginManagerConfig(t)
	viper.Set("plugins.mysql", "not-a-list")

	pm := NewPluginManager()
	if err := pm.LoadPlugins(); err != nil {
		t.Fatalf("LoadPlugins should keep other plugins alive, got %v", err)
	}
	if _, ok := pm.GetPlugin("mysql_plugin"); ok {
		t.Fatal("plugin with failed Init must not be registered")
	}
	if pm.pending["mysql_plugin"] == nil {
		t.Fatal("failed plugin must be retained for retry")
	}
	if _, ok := pm.GetPlugin("http_plugin"); !ok {
		t.Fatal("http plugin should still be registered")
	}
	if _, ok := pm.GetPlugin("version_plugin"); !ok {
		t.Fatal("version plugin should still be registered")
	}
}

func TestReloadConfigRetriesFailedPlugin(t *testing.T) {
	for _, tc := range []struct {
		name, key      string
		invalid, valid interface{}
	}{
		{"mysql_plugin", "plugins.mysql", "not-a-list", validMySQLConfig()},
		{"mssql_plugin", "plugins.mssql", "not-a-list", validMySQLConfig()},
		{"pgsql_plugin", "plugins.pgsql", "not-a-list", validMySQLConfig()},
		{"oracledb_plugin", "plugins.oracledb", "not-a-list", validMySQLConfig()},
		{"http_plugin", "plugins.http.allow_targets", map[string]string{"host": "127.0.0.1"}, []string{"127.0.0.1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetPluginManagerConfig(t)
			viper.Set(tc.key, tc.invalid)
			pm := NewPluginManager()
			if err := pm.LoadPlugins(); err != nil {
				t.Fatal(err)
			}
			pending := pm.pending[tc.name]
			if pending == nil || len(pm.pending) != 1 {
				t.Fatal("only the failed plugin must be pending")
			}
			healthy, ok := pm.GetPlugin("version_plugin")
			if !ok {
				t.Fatal("healthy plugin must remain available")
			}
			for attempt := 0; attempt < 2; attempt++ {
				if err := pm.ReloadConfig(); err == nil {
					t.Fatal("invalid configuration must keep reporting an error")
				}
				if _, ok := pm.GetPlugin(tc.name); ok || pm.pending[tc.name] != pending {
					t.Fatal("failed retries must retain the same pending plugin without exposing it")
				}
			}

			viper.Set(tc.key, tc.valid)
			for attempt := 0; attempt < 2; attempt++ {
				if err := pm.ReloadConfig(); err != nil {
					t.Fatal("reload after configuration repair:", err)
				}
				if recovered, ok := pm.GetPlugin(tc.name); !ok || recovered != pending || len(pm.pending) != 0 {
					t.Fatal("recovery must publish the retained instance and clear pending state")
				}
				if current, ok := pm.GetPlugin("version_plugin"); !ok || current != healthy {
					t.Fatal("recovery must not replace an unrelated healthy plugin")
				}
			}

			viper.Set(tc.key, tc.invalid)
			if err := pm.ReloadConfig(); err == nil {
				t.Fatal("a later invalid update must report an error")
			}
			if current, ok := pm.GetPlugin(tc.name); !ok || current != pending || len(pm.pending) != 0 {
				t.Fatal("a recovered plugin must remain registered after a later invalid update")
			}
		})
	}
}

func TestReloadConfigStillBadKeepsPending(t *testing.T) {
	resetPluginManagerConfig(t)
	viper.Set("plugins.mysql", "not-a-list")
	viper.Set("plugins.mssql", "not-a-list")
	viper.Set("plugins.pgsql", validMySQLConfig())
	pm := NewPluginManager()
	if err := pm.LoadPlugins(); err != nil {
		t.Fatal(err)
	}
	healthy, ok := pm.GetPlugin("pgsql_plugin")
	if !ok {
		t.Fatal("healthy database plugin must be registered")
	}
	viper.Set("plugins.pgsql", []map[string]interface{}{{"config_key": "updated", "host": "new-host"}})
	if err := pm.ReloadConfig(); err == nil {
		t.Fatal("ReloadConfig should report an error while configurations remain invalid")
	}
	for _, name := range []string{"mysql_plugin", "mssql_plugin"} {
		if _, ok := pm.GetPlugin(name); ok || pm.pending[name] == nil {
			t.Fatal("still-invalid plugins must remain pending")
		}
	}
	if found := healthy.(*PGSQLPlugin).findConfigByKey("updated"); found == nil || found.Host != "new-host" {
		t.Fatal("pending failures must not block healthy plugin configuration updates")
	}

	viper.Set("plugins.mysql", validMySQLConfig())
	if err := pm.ReloadConfig(); err == nil {
		t.Fatal("the remaining invalid plugin must still report an error")
	}
	if _, ok := pm.GetPlugin("mysql_plugin"); !ok || pm.pending["mysql_plugin"] != nil {
		t.Fatal("a repaired plugin must recover independently of other pending failures")
	}
	if len(pm.pending) != 1 || pm.pending["mssql_plugin"] == nil {
		t.Fatal("only the still-invalid plugin must remain pending")
	}

	viper.Set("plugins.mssql", validMySQLConfig())
	if err := pm.ReloadConfig(); err != nil {
		t.Fatal(err)
	}
	if _, ok := pm.GetPlugin("mssql_plugin"); !ok || len(pm.pending) != 0 {
		t.Fatal("all repaired plugins must eventually recover")
	}
	if current, ok := pm.GetPlugin("pgsql_plugin"); !ok || current != healthy {
		t.Fatal("partial recovery must not replace healthy plugins")
	}
}

func TestReloadConfigRecoversHTTPRouting(t *testing.T) {
	resetPluginManagerConfig(t)
	filename := filepath.Join(t.TempDir(), "config.yaml")
	viper.SetConfigFile(filename)
	viper.SetConfigType("yaml")
	if err := os.WriteFile(filename, []byte("plugins:\n  http:\n    allow_targets:\n      host: 127.0.0.1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := config.ReloadConfig(); err != nil {
		t.Fatal(err)
	}
	pm := NewPluginManager()
	if err := pm.LoadPlugins(); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, "recovered")
	}))
	defer server.Close()
	request := v1.HTTPRequest{Method: http.MethodGet, URL: server.URL, Timeout: 2000}
	for _, version := range []string{"1.0", "2.0"} {
		response, err := pm.HandleMessage(context.Background(), httpFrame(t, version, request).DataFrame)
		if response != nil || err == nil || !strings.Contains(err.Error(), "未找到对应的插件") {
			t.Fatal("pending HTTP plugin must not receive requests")
		}
	}
	if requests.Load() != 0 {
		t.Fatal("pending plugin made an outbound request")
	}

	if err := os.WriteFile(filename, []byte("plugins:\n  http:\n    allow_targets: [127.0.0.1]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := config.ReloadConfig(); err != nil {
		t.Fatal(err)
	}
	if err := pm.ReloadConfig(); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"1.0", "2.0"} {
		response, err := pm.HandleMessage(context.Background(), httpFrame(t, version, request).DataFrame)
		if err != nil || response == nil {
			t.Fatalf("recovered %s HTTP routing failed: %v", version, err)
		}
		got := decodeHTTPResponse(t, response.Data, version)
		if got.StatusCode != http.StatusOK || (got.Body != "recovered" && got.Content != "recovered") {
			t.Fatal("recovered plugin did not return the upstream response")
		}
	}
	if requests.Load() != 2 {
		t.Fatal("each recovered protocol must reach the upstream exactly once")
	}
}

func TestReloadConfigConcurrentRecoveryAndRouting(t *testing.T) {
	resetPluginManagerConfig(t)
	viper.Set("plugins.mysql", "not-a-list")
	pm := NewPluginManager()
	if err := pm.LoadPlugins(); err != nil {
		t.Fatal(err)
	}
	viper.Set("plugins.mysql", validMySQLConfig())
	frame := &payload.DataFrame{Data: `{"specVersion":"2.0","pluginName":"version_plugin","data":{}}`}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < 20; j++ {
				if err := pm.ReloadConfig(); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < 200; j++ {
				if p, ok := pm.GetPlugin("mysql_plugin"); ok && p.(*MySQLPlugin).findConfigByKey("k1") == nil {
					t.Error("recovered plugin became visible before initialization completed")
					return
				}
				if response, err := pm.HandleMessage(context.Background(), frame); err != nil || response == nil {
					t.Errorf("healthy plugin routing failed during recovery: %v", err)
					return
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	if _, ok := pm.GetPlugin("mysql_plugin"); !ok || len(pm.pending) != 0 {
		t.Fatal("concurrent reloads did not complete recovery")
	}
}

// PendingPlugins 是启动界面和热重载日志判断"有没有插件没启用"的依据：
// 名单要稳定有序，并且随着插件恢复而清空。
func TestPendingPluginsTracksUnregisteredPlugins(t *testing.T) {
	resetPluginManagerConfig(t)
	pm := NewPluginManager()
	if got := pm.PendingPlugins(); len(got) != 0 {
		t.Fatalf("还没加载时不应有待恢复的插件: %v", got)
	}

	viper.Set("plugins.pgsql", "not-a-list")
	viper.Set("plugins.mysql", "not-a-list")
	if err := pm.LoadPlugins(); err != nil {
		t.Fatal(err)
	}
	got := pm.PendingPlugins()
	if len(got) != 2 || got[0] != "mysql_plugin" || got[1] != "pgsql_plugin" {
		t.Fatalf("应按字典序列出初始化失败的插件，实际 %v", got)
	}
	// 返回的是副本，调用方改动它不能影响管理器内部状态
	got[0] = "tampered"
	if again := pm.PendingPlugins(); again[0] != "mysql_plugin" {
		t.Fatalf("PendingPlugins 不应暴露内部状态: %v", again)
	}

	viper.Set("plugins.mysql", validMySQLConfig())
	if err := pm.ReloadConfig(); err == nil {
		t.Fatal("还有插件没恢复时 ReloadConfig 应继续报错")
	}
	if got := pm.PendingPlugins(); len(got) != 1 || got[0] != "pgsql_plugin" {
		t.Fatalf("只应剩下仍未恢复的插件，实际 %v", got)
	}

	viper.Set("plugins.pgsql", validMySQLConfig())
	if err := pm.ReloadConfig(); err != nil {
		t.Fatal(err)
	}
	if got := pm.PendingPlugins(); len(got) != 0 {
		t.Fatalf("全部恢复后名单应为空，实际 %v", got)
	}
}
