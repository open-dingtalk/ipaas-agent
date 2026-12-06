package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	v1 "github.com/open-dingtalk/ipaas-agent/pkg/config/v1"
	"github.com/open-dingtalk/ipaas-agent/pkg/logger"
	"github.com/sirupsen/logrus"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestLoadConfig(t *testing.T) {
	resetConfigForTest(t)
	// 创建一个临时配置文件
	configContent := `
auth:
  clientID: "clientID111"
  clientSecret: "clientSecret"
  openAPIHost: "openAPIHost"
plugins:
  - type: "mysql"
    host: "localhost"
    port: 3306
    username: "root"
    password: "root"
    database: "example"
    configKey: "default"
  - type: "mysql"
    host: "localhost"
    port: 3307
    username: "root"
    password: "root"
    database: "example"
    configKey: "default2"
`
	configFile, err := os.Create(filepath.Join(t.TempDir(), "config.yaml"))
	require.NoError(t, err)
	defer os.Remove(configFile.Name())

	_, err = configFile.Write([]byte(configContent))
	require.NoError(t, err)
	configFile.Close()

	// 设置 Viper 读取临时配置文件
	viper.SetConfigType("yaml")
	viper.SetConfigFile(configFile.Name())

	// 打印配置文件内容
	err = viper.ReadInConfig()
	require.NoError(t, err)

	configMap := viper.AllSettings()
	for key, value := range configMap {
		t.Logf("%s: %v\n", key, value)
	}

	// LoadConfig searches by name, so register the directory as well as the explicit file.
	viper.AddConfigPath(filepath.Dir(configFile.Name()))
	require.NoError(t, LoadConfig())
	auth := GetAuthClientConfig()

	// 验证配置内容
	require.Equal(t, "clientID111", auth.ClientID)
	require.Equal(t, "clientSecret", auth.ClientSecret)
	require.Equal(t, "openAPIHost", auth.OpenAPIHost)

	// require.Len(t, config.Plugins, 2)
	// require.Equal(t, "mysql", config.Plugins[0].Type)
	// require.Equal(t, "localhost", config.Plugins[0].ClientPluginOptions.(*v1.MySQLPluginOptions).Host)
	// require.Equal(t, 3306, config.Plugins[0].ClientPluginOptions.(*v1.MySQLPluginOptions).Port)
	// require.Equal(t, "root", config.Plugins[0].ClientPluginOptions.(*v1.MySQLPluginOptions).Username)
	// require.Equal(t, "root", config.Plugins[0].ClientPluginOptions.(*v1.MySQLPluginOptions).Password)
	// require.Equal(t, "example", config.Plugins[0].ClientPluginOptions.(*v1.MySQLPluginOptions).Database)
	// require.Equal(t, "default", config.Plugins[0].ClientPluginOptions.(*v1.MySQLPluginOptions).ConfigKey)

	// require.Equal(t, "mysql", config.Plugins[1].Type)
	// require.Equal(t, "localhost", config.Plugins[1].ClientPluginOptions.(*v1.MySQLPluginOptions).Host)
	// require.Equal(t, 3307, config.Plugins[1].ClientPluginOptions.(*v1.MySQLPluginOptions).Port)
	// require.Equal(t, "root", config.Plugins[1].ClientPluginOptions.(*v1.MySQLPluginOptions).Username)
	// require.Equal(t, "root", config.Plugins[1].ClientPluginOptions.(*v1.MySQLPluginOptions).Password)
	// require.Equal(t, "example", config.Plugins[1].ClientPluginOptions.(*v1.MySQLPluginOptions).Database)
	// require.Equal(t, "default2", config.Plugins[1].ClientPluginOptions.(*v1.MySQLPluginOptions).ConfigKey)
}

func resetConfigForTest(t *testing.T) {
	t.Helper()
	mu.Lock()
	viper.Reset()
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		viper.Reset()
		mu.Unlock()
	})
}

func loadConfigForTest(t *testing.T, content string) string {
	t.Helper()
	resetConfigForTest(t)
	filename := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(filename, []byte(content), 0600))
	viper.SetConfigFile(filename)
	viper.SetConfigType("yaml")
	require.NoError(t, ReloadConfig())
	return filename
}

func TestSnapshotPreservesDefaultsAndEnvironment(t *testing.T) {
	filename := loadConfigForTest(t, "auth:\n  clientID: file-id\n  openAPIHost: file-host\n")
	viper.AddConfigPath(filepath.Dir(filename))
	t.Setenv("IPAAS_AGENT_AUTH_OPEN_API_HOST", "bound-host")
	t.Setenv("AUTH.CLIENTID", "automatic-id")
	require.NoError(t, LoadConfig())

	before := Snapshot()
	require.Equal(t, "automatic-id", before.GetString("auth.clientID"))
	require.Equal(t, "bound-host", before.GetString("auth.openAPIHost"))
	for _, key := range []string{"auth.mysql.allow_remote", "auth.mssql.allow_remote"} {
		require.True(t, before.IsSet(key))
		require.False(t, before.GetBool(key))
	}

	t.Setenv("IPAAS_AGENT_AUTH_OPEN_API_HOST", "new-bound-host")
	require.NoError(t, os.WriteFile(filename, []byte("auth:\n  clientID: new-file-id\n"), 0600))
	require.NoError(t, ReloadConfig())
	after := Snapshot()
	require.Equal(t, "new-bound-host", after.GetString("auth.openAPIHost"))
	require.Equal(t, "automatic-id", after.GetString("auth.clientID"))
	require.Equal(t, "new-bound-host", GetAuthClientConfig().OpenAPIHost)
	require.Equal(t, "bound-host", before.GetString("auth.openAPIHost"))
	require.True(t, after.IsSet("auth.mysql.allow_remote"))
	require.False(t, after.GetBool("auth.mysql.allow_remote"))
	require.True(t, after.IsSet("auth.mssql.allow_remote"))
	require.False(t, after.GetBool("auth.mssql.allow_remote"))
}

func TestSnapshotPreservesEnvironmentOnlyDatabaseAuthorization(t *testing.T) {
	for _, plugin := range []string{"mysql", "mssql", "pgsql", "oracledb"} {
		t.Run(plugin, func(t *testing.T) {
			filename := loadConfigForTest(t, "{}\n")
			viper.AddConfigPath(filepath.Dir(filename))
			key := "auth." + plugin + ".allow_remote"
			env := "AUTH." + strings.ToUpper(plugin) + ".ALLOW_REMOTE"
			t.Setenv(env, "true")
			require.NoError(t, LoadConfig())
			require.True(t, viper.GetBool(key), "fixture must be readable through AutomaticEnv")
			before := Snapshot()
			require.True(t, before.GetBool(key), "snapshot must preserve environment-only authorization")
			t.Setenv(env, "false")
			require.NoError(t, ReloadConfig())
			require.False(t, Snapshot().GetBool(key))
			require.True(t, before.GetBool(key), "environment changes must not mutate old snapshots")
		})
	}
}

func TestSnapshotDoesNotShareNestedContainers(t *testing.T) {
	loadConfigForTest(t, `plugins:
  mysql:
    - host: original-host
      options:
        labels: [original-label]
        optional: null
`)
	viper.Set("typed", []map[string][]string{{"labels": {"typed-label"}}})
	viper.Set("array", [1][]string{{"array-label"}})
	viper.Set("nil_slice", []string(nil))
	viper.Set("nil_map", map[string]string(nil))

	first, second := Snapshot(), Snapshot()
	plugin := first.Get("plugins.mysql").([]any)[0].(map[string]any)
	plugin["host"] = "changed-host"
	plugin["options"].(map[string]any)["labels"].([]any)[0] = "changed-label"
	first.Get("typed").([]map[string][]string)[0]["labels"][0] = "changed-typed-label"
	first.Get("array").([1][]string)[0][0] = "changed-array-label"
	first.Set("plugins.http.allow_targets", []string{"snapshot-only"})
	assertOriginal := func(snapshot *viper.Viper) {
		t.Helper()
		plugin := snapshot.Get("plugins.mysql").([]any)[0].(map[string]any)
		require.Equal(t, "original-host", plugin["host"])
		require.Equal(t, "original-label", plugin["options"].(map[string]any)["labels"].([]any)[0])
		require.Equal(t, "typed-label", snapshot.Get("typed").([]map[string][]string)[0]["labels"][0])
		require.Equal(t, "array-label", snapshot.Get("array").([1][]string)[0][0])
		require.False(t, snapshot.IsSet("plugins.http.allow_targets"))
		require.Nil(t, snapshot.Get("nil_slice").([]string))
		require.Nil(t, snapshot.Get("nil_map").(map[string]string))
	}
	assertOriginal(second)
	assertOriginal(Snapshot())

	viper.Get("typed").([]map[string][]string)[0]["labels"][0] = "source-changed"
	viper.Get("plugins.mysql").([]any)[0].(map[string]any)["host"] = "source-changed"
	assertOriginal(second)
}

func TestReloadConfigKeepsLastValidOnError(t *testing.T) {
	const secret = "sentinel-private-credential"
	filename := loadConfigForTest(t, "auth:\n  clientID: valid\n  clientSecret: "+secret+"\nremoved: old\n")
	before := Snapshot().AllSettings()
	invalid := "auth:\n  clientID: changed\n" + secret + ": first\n" + secret + ": second\n"
	require.NoError(t, os.WriteFile(filename, []byte(invalid), 0600))

	probe := viper.New()
	probe.SetConfigFile(filename)
	rawErr := probe.ReadInConfig()
	require.ErrorContains(t, rawErr, secret, "fixture must provoke a parser error containing a secret")
	// 失败原因要能区分（否则现场只能看到一句"读取失败"），但只允许出现不含配置内容的分类。
	wantErr := map[string]string{
		"invalid-yaml": `^failed to read configuration: invalid YAML near line \d+$`,
		"missing-file": `^failed to read configuration: file not found$`,
	}
	for _, failure := range []string{"invalid-yaml", "missing-file"} {
		t.Run(failure, func(t *testing.T) {
			if failure == "missing-file" {
				require.NoError(t, os.Remove(filename))
			}
			err := ReloadConfig()
			require.Error(t, err)
			require.Regexp(t, wantErr[failure], err.Error())
			require.NotContains(t, fmt.Sprintf("%+v", err), secret)
			require.NotContains(t, fmt.Sprintf("%#v", err), secret)
			require.Equal(t, before, Snapshot().AllSettings())
			require.Equal(t, "valid", GetAuthClientConfig().ClientID)
			require.Equal(t, secret, GetAuthClientConfig().ClientSecret)
		})
	}

	require.NoError(t, os.WriteFile(filename, []byte("auth:\n  clientID: recovered\n"), 0600))
	require.NoError(t, ReloadConfig())
	require.Equal(t, "recovered", GetAuthClientConfig().ClientID)
	require.False(t, Snapshot().IsSet("removed"), "reload must replace, not merge, file settings")
}

func concurrentConfig(id string) []byte {
	return []byte(fmt.Sprintf("auth:\n  clientID: %s\n  clientSecret: %s\nplugins:\n  mysql:\n    - host: original\n", id, id))
}

func TestConcurrentReloadSnapshotAndAuth(t *testing.T) {
	filename := loadConfigForTest(t, string(concurrentConfig("first")))
	watchConfigForTest(t, nil)
	start := make(chan struct{})
	var wg sync.WaitGroup
	run := func(fn func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			fn()
		}()
	}
	for n := 0; n < 2; n++ {
		run(func() {
			for i := 0; i < 150; i++ {
				if err := ReloadConfig(); err != nil {
					t.Errorf("reload: %v", err)
					return
				}
			}
		})
	}
	for n := 0; n < 4; n++ {
		run(func() {
			for i := 0; i < 300; i++ {
				snapshot := Snapshot()
				id := snapshot.GetString("auth.clientID")
				if (id != "first" && id != "second") || id != snapshot.GetString("auth.clientSecret") {
					t.Error("snapshot mixed configuration generations")
					return
				}
				plugin := snapshot.Get("plugins.mysql").([]any)[0].(map[string]any)
				if plugin["host"] != "original" {
					t.Error("snapshot shared a plugin map")
					return
				}
				plugin["host"] = "snapshot-only"
				auth := GetAuthClientConfig()
				if (auth.ClientID != "first" && auth.ClientID != "second") || auth.ClientID != auth.ClientSecret {
					t.Error("auth mixed configuration generations")
					return
				}
			}
		})
	}
	run(func() {
		for i := 0; i < 100; i++ {
			id := []string{"first", "second"}[i%2]
			temporary := filename + ".next"
			if err := os.WriteFile(temporary, concurrentConfig(id), 0600); err != nil {
				t.Errorf("write: %v", err)
				return
			}
			if err := os.Rename(temporary, filename); err != nil {
				t.Errorf("replace: %v", err)
				return
			}
			if err := ReloadConfig(); err != nil {
				t.Errorf("reload replacement: %v", err)
				return
			}
		}
	})
	close(start)
	wg.Wait()
}

func waitForWatcherDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("configuration watcher did not stop")
	}
}

func watchConfigForTest(t *testing.T, onChange func()) (context.CancelFunc, <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done, err := startConfigWatcher(ctx, onChange)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		waitForWatcherDone(t, done)
	})
	return cancel, done
}

func waitForConfigChange(t *testing.T, changes <-chan string, want string) {
	t.Helper()
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case got := <-changes:
			if got == want {
				return
			}
		case <-timeout.C:
			t.Fatalf("configuration watcher did not observe %q", want)
		}
	}
}

func replaceConfigForTest(t *testing.T, filename, id string) {
	t.Helper()
	temporary := filename + ".next"
	require.NoError(t, os.WriteFile(temporary, concurrentConfig(id), 0600))
	require.NoError(t, os.Rename(temporary, filename))
}

func TestWatchConfigWriteReplaceAndCancel(t *testing.T) {
	filename := loadConfigForTest(t, string(concurrentConfig("initial")))
	changes := make(chan string, 128)
	cancel, done := watchConfigForTest(t, func() {
		// Reacquire both lock modes; the file may be absent during remove/recreate.
		_ = ReloadConfig()
		snapshot := Snapshot()
		auth := GetAuthClientConfig()
		changes <- snapshot.GetString("auth.clientID") + ":" + auth.ClientID
	})

	// Registration is synchronous: no sleep before the first filesystem change.
	require.NoError(t, os.WriteFile(filename, concurrentConfig("written"), 0600))
	waitForConfigChange(t, changes, "written:written")
	for _, id := range []string{"replacement-one", "replacement-two"} {
		replaceConfigForTest(t, filename, id)
		waitForConfigChange(t, changes, id+":"+id)
	}
	require.NoError(t, os.Remove(filename))
	require.NoError(t, os.WriteFile(filename, concurrentConfig("recreated"), 0600))
	waitForConfigChange(t, changes, "recreated:recreated")

	cancel()
	waitForWatcherDone(t, done)
	pending := len(changes)
	replaceConfigForTest(t, filename, "after-cancel")
	require.Equal(t, "recreated", GetAuthClientConfig().ClientID)
	require.Len(t, changes, pending)
}

func TestWatchConfigSymlinkReplacement(t *testing.T) {
	for _, mode := range []string{"file-link", "configmap-link"} {
		t.Run(mode, func(t *testing.T) {
			filename := loadConfigForTest(t, string(concurrentConfig("initial")))
			dir := filepath.Dir(filename)
			for _, version := range []string{"v1", "v2"} {
				require.NoError(t, os.Mkdir(filepath.Join(dir, version), 0700))
				require.NoError(t, os.WriteFile(filepath.Join(dir, version, "config.yaml"), concurrentConfig(version), 0600))
			}
			require.NoError(t, os.Remove(filename))
			link := filename
			target := filepath.Join("v1", "config.yaml")
			nextTarget := filepath.Join("v2", "config.yaml")
			if mode == "configmap-link" {
				require.NoError(t, os.Symlink(filepath.Join("..data", "config.yaml"), filename))
				link = filepath.Join(dir, "..data")
				target, nextTarget = "v1", "v2"
			}
			require.NoError(t, os.Symlink(target, link))
			require.NoError(t, ReloadConfig())
			changes := make(chan string, 128)
			watchConfigForTest(t, func() { changes <- Snapshot().GetString("auth.clientID") })
			require.NoError(t, os.Symlink(nextTarget, link+".next"))
			require.NoError(t, os.Rename(link+".next", link))
			waitForConfigChange(t, changes, "v2")
			require.Equal(t, "v2", GetAuthClientConfig().ClientID)
		})
	}
}

// 符号链接指向其他目录的目标文件时，直接编辑目标文件也必须触发热加载（只监听链接目录会漏掉该事件）。
func TestWatchConfigSymlinkTargetDirEdit(t *testing.T) {
	filename := loadConfigForTest(t, string(concurrentConfig("initial")))
	targetDir := t.TempDir()
	target := filepath.Join(targetDir, "config.yaml")
	require.NoError(t, os.WriteFile(target, concurrentConfig("v1"), 0600))
	require.NoError(t, os.Remove(filename))
	require.NoError(t, os.Symlink(target, filename))
	require.NoError(t, ReloadConfig())
	changes := make(chan string, 128)
	watchConfigForTest(t, func() { changes <- Snapshot().GetString("auth.clientID") })

	// 直接写目标文件（不经过链接目录）
	require.NoError(t, os.WriteFile(target, concurrentConfig("v1-edit"), 0600))
	waitForConfigChange(t, changes, "v1-edit")
	require.Equal(t, "v1-edit", GetAuthClientConfig().ClientID)

	// 链接重指向新目标目录后，新目标目录的直接编辑同样要触发
	nextDir := t.TempDir()
	nextTarget := filepath.Join(nextDir, "config.yaml")
	require.NoError(t, os.WriteFile(nextTarget, concurrentConfig("v2"), 0600))
	require.NoError(t, os.Symlink(nextTarget, filename+".next"))
	require.NoError(t, os.Rename(filename+".next", filename))
	waitForConfigChange(t, changes, "v2")
	require.NoError(t, os.WriteFile(nextTarget, concurrentConfig("v2-edit"), 0600))
	waitForConfigChange(t, changes, "v2-edit")
	require.Equal(t, "v2-edit", GetAuthClientConfig().ClientID)

	// 第三次换目标：多轮轮换后 Add/Remove/推进逻辑仍成立，新目标直写照常触发
	thirdDir := t.TempDir()
	thirdTarget := filepath.Join(thirdDir, "config.yaml")
	require.NoError(t, os.WriteFile(thirdTarget, concurrentConfig("v3"), 0600))
	require.NoError(t, os.Symlink(thirdTarget, filename+".next"))
	require.NoError(t, os.Rename(filename+".next", filename))
	waitForConfigChange(t, changes, "v3")
	require.NoError(t, os.WriteFile(thirdTarget, concurrentConfig("v3-edit"), 0600))
	waitForConfigChange(t, changes, "v3-edit")
	require.Equal(t, "v3-edit", GetAuthClientConfig().ClientID)
}

// ConfigMap 每次轮换都会删掉旧的时间戳目录，而目录被删时 fsnotify 已经自动移除了监听
// （inotify 的 IN_DELETE_SELF、kqueue 的 NOTE_DELETE 都会走同一条自动移除路径）。
// 随后的 Remove 必然返回 ErrNonExistentWatch：那是正常路径，不是故障，
// 记成 Error 会让主部署形态每次配置更新都刷一条误导性报错。
func TestWatchConfigRotationDoesNotLogWatchRemovalAsError(t *testing.T) {
	filename := loadConfigForTest(t, string(concurrentConfig("initial")))
	dir := filepath.Dir(filename)
	for _, version := range []string{"v1", "v2"} {
		require.NoError(t, os.Mkdir(filepath.Join(dir, version), 0700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, version, "config.yaml"), concurrentConfig(version), 0600))
	}
	require.NoError(t, os.Remove(filename))
	require.NoError(t, os.Symlink(filepath.Join("..data", "config.yaml"), filename))
	link := filepath.Join(dir, "..data")
	require.NoError(t, os.Symlink("v1", link))
	require.NoError(t, ReloadConfig())

	output := &configErrorLog{failed: make(chan struct{}, 1)}
	oldOutput := logger.Log1.Out
	oldHooks := logger.Log1.ReplaceHooks(make(logrus.LevelHooks))
	logger.Log1.SetOutput(output)
	t.Cleanup(func() {
		logger.Log1.SetOutput(oldOutput)
		logger.Log1.ReplaceHooks(oldHooks)
	})

	// 窗口拉长，保证"删旧目录"的事件先被 watcher 消费（监听随之自动移除），再轮到同步里的 Remove。
	// 恢复要先注册，保证在 watcher 退出之后才执行（Cleanup 后进先出）。
	previousDebounce := watchDebounce
	watchDebounce = 500 * time.Millisecond
	t.Cleanup(func() { watchDebounce = previousDebounce })
	changes := make(chan string, 128)
	cancel, done := watchConfigForTest(t, func() { changes <- Snapshot().GetString("auth.clientID") })

	require.NoError(t, os.Symlink("v2", link+".next"))
	require.NoError(t, os.Rename(link+".next", link))
	require.NoError(t, os.RemoveAll(filepath.Join(dir, "v1")))
	time.Sleep(50 * time.Millisecond)
	waitForConfigChange(t, changes, "v2")
	require.Equal(t, "v2", GetAuthClientConfig().ClientID)
	cancel()
	waitForWatcherDone(t, done)
	require.NotContains(t, output.String(), "failed to remove old configuration target directory watch")
}

type configErrorLog struct {
	bytes.Buffer
	failed chan struct{}
}

func (log *configErrorLog) Write(p []byte) (int, error) {
	n, err := log.Buffer.Write(p)
	if bytes.Contains(p, []byte("failed to read configuration")) {
		select {
		case log.failed <- struct{}{}:
		default:
		}
	}
	return n, err
}

func TestWatchConfigInvalidYAMLIsSafeAndRecovers(t *testing.T) {
	const secret = "sentinel-watcher-secret"
	filename := loadConfigForTest(t, string(concurrentConfig("initial")))
	output := &configErrorLog{failed: make(chan struct{}, 1)}
	oldOutput := logger.Log1.Out
	oldHooks := logger.Log1.ReplaceHooks(make(logrus.LevelHooks))
	logger.Log1.SetOutput(output)
	t.Cleanup(func() {
		logger.Log1.SetOutput(oldOutput)
		logger.Log1.ReplaceHooks(oldHooks)
	})
	changes := make(chan string, 128)
	cancel, done := watchConfigForTest(t, func() { changes <- GetAuthClientConfig().ClientID })
	temporary := filename + ".next"
	require.NoError(t, os.WriteFile(temporary, []byte(secret+": first\n"+secret+": second\n"), 0600))
	require.NoError(t, os.Rename(temporary, filename))
	select {
	case <-output.failed:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not report the invalid YAML safely")
	}
	require.Equal(t, "initial", Snapshot().GetString("auth.clientID"))
	require.Equal(t, "initial", GetAuthClientConfig().ClientID)
	replaceConfigForTest(t, filename, "recovered")
	select {
	case got := <-changes:
		require.Equal(t, "recovered", got, "failed reload must not invoke onChange")
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not recover after invalid YAML")
	}
	cancel()
	waitForWatcherDone(t, done)
	require.NotContains(t, output.String(), secret)
}

// 换目标到暂为坏 YAML 的新目录：重载失败后新目录仍须已监听，
// 之后仅在新目录直写修复配置（链接目录无事件）也必须触发热加载。
func TestWatchConfigRetargetInvalidThenDirectFix(t *testing.T) {
	filename := loadConfigForTest(t, string(concurrentConfig("initial")))
	dirA := t.TempDir()
	targetA := filepath.Join(dirA, "config.yaml")
	require.NoError(t, os.WriteFile(targetA, concurrentConfig("v1"), 0600))
	require.NoError(t, os.Remove(filename))
	require.NoError(t, os.Symlink(targetA, filename))
	require.NoError(t, ReloadConfig())

	output := &configErrorLog{failed: make(chan struct{}, 1)}
	oldOutput := logger.Log1.Out
	oldHooks := logger.Log1.ReplaceHooks(make(logrus.LevelHooks))
	logger.Log1.SetOutput(output)
	t.Cleanup(func() {
		logger.Log1.SetOutput(oldOutput)
		logger.Log1.ReplaceHooks(oldHooks)
	})
	changes := make(chan string, 128)
	watchConfigForTest(t, func() { changes <- Snapshot().GetString("auth.clientID") })

	dirB := t.TempDir()
	targetB := filepath.Join(dirB, "config.yaml")
	require.NoError(t, os.WriteFile(targetB, []byte("dup: first\ndup: second\n"), 0600))
	require.NoError(t, os.Symlink(targetB, filename+".next"))
	require.NoError(t, os.Rename(filename+".next", filename))
	select {
	case <-output.failed:
	case <-time.After(5 * time.Second):
		t.Fatalf("watcher did not attempt reload of the invalid retargeted config; logs:\n%s", output.String())
	}
	require.Equal(t, "v1", GetAuthClientConfig().ClientID)

	// 直写新目录修复配置；若新目录未监听则此处永远等不到变更
	require.NoError(t, os.WriteFile(targetB, concurrentConfig("v2-fixed"), 0600))
	waitForConfigChange(t, changes, "v2-fixed")
	require.Equal(t, "v2-fixed", GetAuthClientConfig().ClientID)
}

// 目标目录的监听补加失败后，即使被监听目录再无任何事件，也必须靠定时器自己重试到成功。
// 只由事件驱动的话，ConfigMap 轮换删掉旧目录后就再也没有事件来触发重试，
// 新目录里的直写修复永远收不到，配置/授权策略长期停留旧值。
func TestWatchConfigPendingWatchRetriesWithoutEvents(t *testing.T) {
	filename := loadConfigForTest(t, string(concurrentConfig("initial")))
	dirA := t.TempDir()
	targetA := filepath.Join(dirA, "config.yaml")
	require.NoError(t, os.WriteFile(targetA, concurrentConfig("v1"), 0600))
	require.NoError(t, os.Remove(filename))
	require.NoError(t, os.Symlink(targetA, filename))
	require.NoError(t, ReloadConfig())

	dirB := t.TempDir()
	targetB := filepath.Join(dirB, "config.yaml")
	require.NoError(t, os.WriteFile(targetB, concurrentConfig("v2"), 0600))
	// macOS 的 t.TempDir() 在 /var/folders 下，而 watcher 拿到的是 EvalSymlinks 解析后的
	// /private/var/...；注入失败必须按解析后的目录名比对，否则永远命中不了。
	dirBReal, err := filepath.EvalSymlinks(dirB)
	require.NoError(t, err)

	// 前两次补加 dirB 监听失败、之后放行：失败次数固定，后续重试只能来自定时器。
	// 还原要先注册，保证在 watcher 退出之后才执行（Cleanup 后进先出）。
	previousAddWatch := addWatch
	previousRetryInterval := watchRetryInterval
	watchRetryInterval = 20 * time.Millisecond
	var attempts int32
	addWatch = func(w *fsnotify.Watcher, dir string) error {
		if dir == dirBReal && atomic.AddInt32(&attempts, 1) <= 2 {
			return errors.New("injected watch failure")
		}
		return previousAddWatch(w, dir)
	}
	t.Cleanup(func() {
		addWatch = previousAddWatch
		watchRetryInterval = previousRetryInterval
	})

	changes := make(chan string, 128)
	watchConfigForTest(t, func() { changes <- Snapshot().GetString("auth.clientID") })

	require.NoError(t, os.Symlink(targetB, filename+".next"))
	require.NoError(t, os.Rename(filename+".next", filename))
	waitForConfigChange(t, changes, "v2")

	// 此刻 dirB 的监听仍未加上，而链接目录不会再有事件：直写新目录必须最终被看到
	require.NoError(t, os.WriteFile(targetB, concurrentConfig("v3-direct"), 0600))
	waitForConfigChange(t, changes, "v3-direct")
	require.Equal(t, "v3-direct", GetAuthClientConfig().ClientID)
	require.GreaterOrEqual(t, atomic.LoadInt32(&attempts), int32(3), "补加监听必须由定时器重试到成功")
}

// 重试定时器必须自主重排：syncConfig 再次失败会把 pendingWatchRetryAt 往后推，而 armWatchRetry
// 在定时器已存在时不重排，于是先排定的那个定时器会早于新的重试时间到点。到点时若只判"还没到时间"
// 就返回，watchRetryC 已置空又没人再排定，补加监听就永久停摆——正是上一个用例要防的后果。
func TestWatchConfigPendingWatchRearmsWhenRetryDeadlinePushed(t *testing.T) {
	filename := loadConfigForTest(t, string(concurrentConfig("initial")))
	dirA := t.TempDir()
	targetA := filepath.Join(dirA, "config.yaml")
	require.NoError(t, os.WriteFile(targetA, concurrentConfig("v1"), 0600))
	require.NoError(t, os.Remove(filename))
	require.NoError(t, os.Symlink(targetA, filename))
	require.NoError(t, ReloadConfig())

	dirB := t.TempDir()
	targetB := filepath.Join(dirB, "config.yaml")
	require.NoError(t, os.WriteFile(targetB, concurrentConfig("v2"), 0600))
	dirBReal, err := filepath.EvalSymlinks(dirB)
	require.NoError(t, err)

	previousAddWatch := addWatch
	previousRetryInterval := watchRetryInterval
	previousDebounce := watchDebounce
	// 重试间隔要明显长于去抖窗口，才能在定时器到点之前塞进第二次失败的同步。
	watchRetryInterval = 200 * time.Millisecond
	watchDebounce = 5 * time.Millisecond
	var attempts int32
	addWatch = func(w *fsnotify.Watcher, dir string) error {
		if dir == dirBReal && atomic.AddInt32(&attempts, 1) <= 2 {
			return errors.New("injected watch failure")
		}
		return previousAddWatch(w, dir)
	}
	t.Cleanup(func() {
		addWatch = previousAddWatch
		watchRetryInterval = previousRetryInterval
		watchDebounce = previousDebounce
	})

	changes := make(chan string, 128)
	watchConfigForTest(t, func() { changes <- Snapshot().GetString("auth.clientID") })

	require.NoError(t, os.Symlink(targetB, filename+".next"))
	require.NoError(t, os.Rename(filename+".next", filename))
	waitForConfigChange(t, changes, "v2")

	// 第二次失败的同步必须由"相关事件"触发：写链接目录里的无关文件只会走 retryPendingWatch 分支，
	// 推不动 pendingWatchRetryAt，这条用例就测不出重排缺口（第一版写法因此假绿）。
	// 这里改的是旧目标文件 targetA——补加 dirB 失败时 realConfigFile 不推进，dirA 仍在监听里，
	// 它的事件满足 cleanName == realConfigFile，会真正走一次 syncConfig。
	require.NoError(t, os.WriteFile(targetA, concurrentConfig("v1-noise"), 0600))
	waitForConfigChange(t, changes, "v2")
	require.GreaterOrEqual(t, atomic.LoadInt32(&attempts), int32(2), "第二次同步必须已再次失败并把重试时间推后")

	// 此后不再制造任何事件：直写 dirB 只能靠定时器自主重排后被看到。
	require.NoError(t, os.WriteFile(targetB, concurrentConfig("v3-direct"), 0600))
	waitForConfigChange(t, changes, "v3-direct")
	require.Equal(t, "v3-direct", GetAuthClientConfig().ClientID)
}

// 监听失败的原因（inotify 观察数达上限的 ENOSPC、目录权限）只有底层 err 能区分，
// 只留固定文案时现场无从定位。fsnotify 的错误串只含路径或 errno、不含配置内容，可以原样带出。
func TestWatchConfigLogsWatchFailureReasonAndDir(t *testing.T) {
	filename := loadConfigForTest(t, string(concurrentConfig("initial")))
	dirA := t.TempDir()
	targetA := filepath.Join(dirA, "config.yaml")
	require.NoError(t, os.WriteFile(targetA, concurrentConfig("v1"), 0600))
	require.NoError(t, os.Remove(filename))
	require.NoError(t, os.Symlink(targetA, filename))
	require.NoError(t, ReloadConfig())

	dirB := t.TempDir()
	targetB := filepath.Join(dirB, "config.yaml")
	require.NoError(t, os.WriteFile(targetB, concurrentConfig("v2"), 0600))
	dirBReal, err := filepath.EvalSymlinks(dirB)
	require.NoError(t, err)

	var buffer bytes.Buffer
	previousOutput := logger.Log1.Out
	previousHooks := logger.Log1.ReplaceHooks(make(logrus.LevelHooks))
	logger.Log1.SetOutput(&buffer)
	t.Cleanup(func() {
		logger.Log1.SetOutput(previousOutput)
		logger.Log1.ReplaceHooks(previousHooks)
	})

	previousAddWatch := addWatch
	injected := errors.New("injected: too many open files")
	addWatch = func(w *fsnotify.Watcher, dir string) error {
		if dir == dirBReal {
			return injected
		}
		return previousAddWatch(w, dir)
	}
	t.Cleanup(func() { addWatch = previousAddWatch })

	changes := make(chan string, 128)
	cancel, done := watchConfigForTest(t, func() { changes <- Snapshot().GetString("auth.clientID") })
	require.NoError(t, os.Symlink(targetB, filename+".next"))
	require.NoError(t, os.Rename(filename+".next", filename))
	waitForConfigChange(t, changes, "v2")

	// 先停 watcher 再读缓冲区：否则 goroutine 可能还在写，-race 会报竞态。
	cancel()
	waitForWatcherDone(t, done)
	logged := buffer.String()
	require.Contains(t, logged, "failed to watch new configuration target directory")
	require.Contains(t, logged, injected.Error(), "日志必须带出底层错误原因")
	require.Contains(t, logged, dirBReal, "日志必须带出失败的目录名")
}

// 链接改指向一个读不了的文件后，重载失败是预期的；但不能因此把"链接变了"一直当成真，
// 否则被监听目录里任何无关文件的事件（最典型的就是 log1.txt，重载失败的报错正好写在这里）
// 都会再触发一次重载，形成"失败 -> 写日志 -> 事件 -> 再失败"的自激。
func TestWatchConfigFailedRetargetIgnoresUnrelatedEvents(t *testing.T) {
	filename := loadConfigForTest(t, string(concurrentConfig("initial")))
	dirA := t.TempDir()
	targetA := filepath.Join(dirA, "config.yaml")
	require.NoError(t, os.WriteFile(targetA, concurrentConfig("v1"), 0600))
	require.NoError(t, os.Remove(filename))
	require.NoError(t, os.Symlink(targetA, filename))
	require.NoError(t, ReloadConfig())

	output := &configErrorLog{failed: make(chan struct{}, 1)}
	oldOutput := logger.Log1.Out
	oldHooks := logger.Log1.ReplaceHooks(make(logrus.LevelHooks))
	logger.Log1.SetOutput(output)
	t.Cleanup(func() {
		logger.Log1.SetOutput(oldOutput)
		logger.Log1.ReplaceHooks(oldHooks)
	})
	changes := make(chan string, 128)
	// 把去抖窗口压到 1 毫秒，下面再把无关事件逐个拉开间隔：这样每个无关事件都落在各自的窗口里，
	// 自激一旦存在，失败次数就会随事件数增长。用默认的 100 毫秒窗口时，这批事件会被并成一两次重载，
	// 这条用例就测不出自激了。恢复要先注册，保证在 watcher 退出之后才执行（Cleanup 后进先出）。
	previousDebounce := watchDebounce
	watchDebounce = time.Millisecond
	t.Cleanup(func() { watchDebounce = previousDebounce })
	cancel, done := watchConfigForTest(t, func() { changes <- Snapshot().GetString("auth.clientID") })

	dirB := t.TempDir()
	targetB := filepath.Join(dirB, "config.yaml")
	require.NoError(t, os.WriteFile(targetB, []byte("dup: first\ndup: second\n"), 0600))
	require.NoError(t, os.Symlink(targetB, filename+".next"))
	require.NoError(t, os.Rename(filename+".next", filename))
	select {
	case <-output.failed:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not attempt reload of the invalid retargeted config")
	}

	// 在链接目录里制造一批与配置无关的事件，每个新文件至少一个 Create。
	const unrelated = 40
	for i := 0; i < unrelated; i++ {
		noise := filepath.Join(filepath.Dir(filename), fmt.Sprintf("log-%d.txt", i))
		require.NoError(t, os.WriteFile(noise, []byte("noise\n"), 0600))
		time.Sleep(5 * time.Millisecond)
	}
	// 用一次真实修复作为哨兵：事件按顺序处理，等到它生效就说明前面的无关事件都已消费完。
	require.NoError(t, os.WriteFile(targetB, concurrentConfig("v2-fixed"), 0600))
	waitForConfigChange(t, changes, "v2-fixed")
	cancel()
	waitForWatcherDone(t, done)

	// 改指向那一下本身会带来少量事件（重命名、创建），各触发一次失败是正常的；
	// 关键是失败次数不能随无关事件的数量增长。
	failures := strings.Count(output.String(), "failed to read configuration")
	require.Less(t, failures, unrelated/4, "unrelated events must not retrigger a failed reload")
}

// 一次保存往往带来一串事件。去抖窗口内的事件必须并成一次重载，
// 否则每个事件都会让全部插件重新初始化一遍，中间状态（写了一半的文件）也会被各加载一次。
func TestWatchConfigCoalescesBurstOfEvents(t *testing.T) {
	filename := loadConfigForTest(t, string(concurrentConfig("initial")))
	// 窗口调大到远超下面这批写入的耗时，让"全部落在同一个窗口里"不依赖机器快慢。
	// 先改值再启动 watcher、watcher 停止后才还原（Cleanup 后进先出），不存在并发读写。
	oldDebounce := watchDebounce
	watchDebounce = 500 * time.Millisecond
	t.Cleanup(func() { watchDebounce = oldDebounce })

	changes := make(chan string, 256)
	cancel, done := watchConfigForTest(t, func() { changes <- Snapshot().GetString("auth.clientID") })

	const burst = 30
	for i := 0; i < burst; i++ {
		replaceConfigForTest(t, filename, fmt.Sprintf("burst-%d", i))
	}
	replaceConfigForTest(t, filename, "burst-final")

	callbacks := 0
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	for last := ""; last != "burst-final"; {
		select {
		case last = <-changes:
			callbacks++
		case <-timeout.C:
			t.Fatal("configuration watcher did not observe the final content of the burst")
		}
	}
	// 再等两个窗口，确认最终内容之后没有迟到的重复回调
	time.Sleep(2 * watchDebounce)
	cancel()
	waitForWatcherDone(t, done)
	callbacks += len(changes)

	require.Equal(t, "burst-final", GetAuthClientConfig().ClientID)
	// 正常是 1 次；留一点余量给"写入恰好跨过窗口边界"的情况，但绝不能与事件数量成正比
	require.LessOrEqual(t, callbacks, 3, "%d 次连续替换应合并为极少数几次重载", burst+1)
}

func TestWatchConfigSetupErrors(t *testing.T) {
	resetConfigForTest(t)
	require.EqualError(t, WatchConfig(context.Background(), nil), "configuration file is not set")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, WatchConfig(ctx, nil), context.Canceled)

	viper.SetConfigFile(filepath.Join(t.TempDir(), "missing", "config.yaml"))
	require.EqualError(t, WatchConfig(context.Background(), nil), "failed to watch configuration directory")
}

// TestGetTimeoutConfig 校验数据库超时的兜底：没配或配成非正数时不能退化成"永不超时"，
// 明显写错单位或数量级的值要被收敛到允许范围内。
func TestGetTimeoutConfig(t *testing.T) {
	resetConfigForTest(t)

	for _, c := range []struct {
		name       string
		configured int
		want       time.Duration
	}{
		{"未配置时用默认值", 0, time.Duration(v1.DefaultDBTimeoutMS) * time.Millisecond},
		{"负数按未配置处理", -1, time.Duration(v1.DefaultDBTimeoutMS) * time.Millisecond},
		{"范围内按配置生效", 1500, 1500 * time.Millisecond},
		{"按秒误写的小值抬到下限", 60, time.Duration(v1.MinDBTimeoutMS) * time.Millisecond},
		{"过大的值压到上限", v1.MaxDBTimeoutMS + 1, time.Duration(v1.MaxDBTimeoutMS) * time.Millisecond},
	} {
		viper.Set("timeout.db_ms", c.configured)
		conf := GetTimeoutConfig()
		require.Equal(t, c.want, conf.DBTimeout(), c.name)
		require.Equal(t, int(c.want/time.Millisecond), conf.DBMS, c.name)
	}
}

// 配置读取成功后要把 timeout 段里"写了但不会按预期生效"的内容提示出来：
// 两个早期文档里出现过、实际从未生效的 HTTP 超时键，以及超出范围的 db_ms。
func TestLoadConfigWarnsAboutIneffectiveTimeoutKeys(t *testing.T) {
	var output bytes.Buffer
	oldOutput := logger.Log1.Out
	oldHooks := logger.Log1.ReplaceHooks(make(logrus.LevelHooks))
	logger.Log1.SetOutput(&output)
	t.Cleanup(func() {
		logger.Log1.SetOutput(oldOutput)
		logger.Log1.ReplaceHooks(oldHooks)
	})

	loadConfigForTest(t, "timeout:\n  http_default_ms: 30000\n  http_max_ms: 0\n  db_ms: 30\n")
	logs := output.String()
	require.Contains(t, logs, "timeout.http_default_ms")
	require.Contains(t, logs, "timeout.http_max_ms")
	require.Contains(t, logs, "timeout.db_ms=30")
	require.Equal(t, time.Duration(v1.MinDBTimeoutMS)*time.Millisecond, GetTimeoutConfig().DBTimeout())

	output.Reset()
	loadConfigForTest(t, "timeout:\n  db_ms: 45000\n")
	require.NotContains(t, output.String(), "timeout.", "valid timeout settings must not warn")
	require.Equal(t, 45*time.Second, GetTimeoutConfig().DBTimeout())
}

// TestGetAuthClientConfigProxy 校验代理配置的两个入口：auth.proxy 优先，client.proxy 兼容旧写法。
func TestGetAuthClientConfigProxy(t *testing.T) {
	// 全量重置而不是逐个键清空：viper 是进程级单例，漏清一个键就会影响后面的用例。
	resetConfigForTest(t)

	viper.Set("auth.clientID", "id")
	viper.Set("auth.clientSecret", "secret")
	viper.Set("auth.proxy", "")
	viper.Set("client.proxy", "http://127.0.0.1:7890")
	require.Equal(t, "http://127.0.0.1:7890", GetAuthClientConfig().Proxy)

	viper.Set("auth.proxy", "http://10.0.0.1:8080")
	require.Equal(t, "http://10.0.0.1:8080", GetAuthClientConfig().Proxy)

	viper.Set("auth.proxy", "")
	viper.Set("client.proxy", "")
	require.Empty(t, GetAuthClientConfig().Proxy, "未配置时保持直连")
}
