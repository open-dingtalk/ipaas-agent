package config

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	v1 "github.com/open-dingtalk/ipaas-agent/pkg/config/v1"
	"github.com/open-dingtalk/ipaas-agent/pkg/logger"
	"github.com/spf13/viper"
)

var (
	glbEnvs map[string]string
	mu      sync.RWMutex
)

func init() {
	glbEnvs = make(map[string]string)
	envs := os.Environ()
	for _, env := range envs {
		pair := strings.SplitN(env, "=", 2)
		if len(pair) != 2 {
			continue
		}
		glbEnvs[pair[0]] = pair[1]
	}
}

func LoadConfig() error {
	mu.Lock()
	defer mu.Unlock()

	logger.Log1.Info("加载配置文件...")

	viper.SetConfigName("config")
	viper.SetConfigType("yaml")
	// 添加配置文件路径
	viper.AddConfigPath(".")
	viper.AddConfigPath("./config")

	if err := readConfigLocked(); err != nil {
		logger.Log1.Error(err)
		return err
	}

	// 启用从环境变量读取配置
	viper.AutomaticEnv()

	// 从环境变量中读取配置
	viper.BindEnv("auth.openAPIHost", "IPAAS_AGENT_AUTH_OPEN_API_HOST")
	viper.BindEnv("auth.proxy", "IPAAS_AGENT_AUTH_PROXY")

	// 注册全部授权键，让 AllSettings 也能捕获仅来自 AutomaticEnv 的值。
	viper.SetDefault("auth.mssql.allow_remote", false)
	viper.SetDefault("auth.mysql.allow_remote", false)
	viper.SetDefault("auth.pgsql.allow_remote", false)
	viper.SetDefault("auth.oracledb.allow_remote", false)
	// 数据库动作的超时兜底：未配置时不至于变成"永不超时"。
	// HTTP 动作的超时不走本地配置，见 plugins/v1.NormalizeHTTPTimeout。
	viper.SetDefault("timeout.db_ms", v1.DefaultDBTimeoutMS)

	return nil
}

// ReloadConfig reloads the current file, keeping the last valid configuration on failure.
func ReloadConfig() error {
	mu.Lock()
	defer mu.Unlock()
	return readConfigLocked()
}

// errReadConfigPrefix 是所有读取失败共用的固定前缀，日志检索与测试都按它匹配。
const errReadConfigPrefix = "failed to read configuration"

// yamlErrorLine 只从解析错误里取行号。YAML 解析错误的其余部分会带上键名乃至键值
// （例如 `mapping key "<密钥>" already defined`），因此除行号外一律不外传。
var yamlErrorLine = regexp.MustCompile(`line (\d+)`)

func readConfigLocked() error {
	// Viper 1.19 publishes the decoded map only after a successful ReadInConfig.
	if err := viper.ReadInConfig(); err != nil {
		return classifyReadConfigError(err)
	}
	warnTimeoutConfigLocked()
	return nil
}

// classifyReadConfigError 把读取失败归到几个固定原因上再返回。
// 原始错误可能带有配置内容（密钥），不能包装也不能写日志；但只回一句
// "failed to read configuration" 又让人无从下手，所以这里只给出不含配置内容的分类：
// 文件不存在 / 无权限 / 第几行 YAML 有问题 / 其他。
func classifyReadConfigError(err error) error {
	var notFound viper.ConfigFileNotFoundError
	var parseErr viper.ConfigParseError
	switch {
	case errors.As(err, &notFound), errors.Is(err, fs.ErrNotExist):
		return errors.New(errReadConfigPrefix + ": file not found")
	case errors.Is(err, fs.ErrPermission):
		return errors.New(errReadConfigPrefix + ": permission denied")
	case errors.As(err, &parseErr):
		if m := yamlErrorLine.FindStringSubmatch(parseErr.Error()); m != nil {
			return errors.New(errReadConfigPrefix + ": invalid YAML near line " + m[1])
		}
		return errors.New(errReadConfigPrefix + ": invalid YAML")
	default:
		return errors.New(errReadConfigPrefix)
	}
}

// warnTimeoutConfigLocked 在每次成功读取配置后检查 timeout 段，把"写了但不会按预期生效"的
// 情况提示出来。只在加载/热更新时调用一次，不放进 GetTimeoutConfig（那是每个请求都会走的路径）。
func warnTimeoutConfigLocked() {
	// 这两个键在早期版本的文档里出现过，但 HTTP 动作的超时从未读取它们：
	// 实际规则是"平台下发值优先，未下发 10 秒，上限 55 秒"。配置了也不报错，只提示一次。
	for _, key := range []string{"timeout.http_default_ms", "timeout.http_max_ms"} {
		if viper.InConfig(key) {
			logger.Log1.Warnf("配置项 %s 不生效，可以删除：HTTP 动作的超时由平台下发，未下发时为 10 秒，上限 55 秒", key)
		}
	}
	if viper.InConfig("timeout.db_ms") {
		configured := viper.GetInt("timeout.db_ms")
		if effective := v1.NormalizeDBTimeoutMS(configured); effective != configured {
			logger.Log1.Warnf("配置项 timeout.db_ms=%d 不在允许范围内（单位毫秒，%d ~ %d，0 表示使用默认值 %d），按 %d 毫秒生效",
				configured, v1.MinDBTimeoutMS, v1.MaxDBTimeoutMS, v1.DefaultDBTimeoutMS, effective)
		}
	}
}

// Snapshot returns an independent, point-in-time Viper for read-only plugin initialization.
func Snapshot() *viper.Viper {
	mu.RLock()
	defer mu.RUnlock()

	snapshot := viper.New()
	for key, value := range viper.AllSettings() {
		// AllSettings retains nested containers; Viper.Set alone does not clone slices.
		snapshot.Set(key, cloneSetting(reflect.ValueOf(value)).Interface())
	}
	return snapshot
}

func cloneSetting(value reflect.Value) reflect.Value {
	switch value.Kind() {
	case reflect.Interface:
		if value.IsNil() {
			return value
		}
		copy := reflect.New(value.Type()).Elem()
		copy.Set(cloneSetting(value.Elem()))
		return copy
	case reflect.Map:
		if value.IsNil() {
			return value
		}
		copy := reflect.MakeMapWithSize(value.Type(), value.Len())
		iter := value.MapRange()
		for iter.Next() {
			copy.SetMapIndex(iter.Key(), cloneSetting(iter.Value()))
		}
		return copy
	case reflect.Slice, reflect.Array:
		var copy reflect.Value
		if value.Kind() == reflect.Slice {
			if value.IsNil() {
				return value
			}
			copy = reflect.MakeSlice(value.Type(), value.Len(), value.Len())
		} else {
			copy = reflect.New(value.Type()).Elem()
		}
		for i := 0; i < value.Len(); i++ {
			copy.Index(i).Set(cloneSetting(value.Index(i)))
		}
		return copy
	default:
		return value
	}
}

// watchRetryInterval 目标目录监听失败后的最小重试间隔。声明成变量便于测试调小。
var watchRetryInterval = 30 * time.Second

// addWatch 是 watcher.Add 的间接层，只为让测试能注入失败、覆盖补加监听的重试路径。
var addWatch = func(watcher *fsnotify.Watcher, dir string) error { return watcher.Add(dir) }

// watchDebounce 是合并文件事件的窗口：窗口内的多个事件只触发一次重载。
// 100 毫秒足以盖住一次保存产生的一串事件，人也感觉不到延迟。声明成变量便于测试调大。
var watchDebounce = 100 * time.Millisecond

// WatchConfig registers synchronously; callbacks run outside mu and cancellation closes the watcher.
func WatchConfig(ctx context.Context, onChange func()) error {
	_, err := startConfigWatcher(ctx, onChange)
	return err
}

func startConfigWatcher(ctx context.Context, onChange func()) (<-chan struct{}, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	mu.RLock()
	filename := viper.ConfigFileUsed()
	mu.RUnlock()
	if filename == "" {
		return nil, errors.New("configuration file is not set")
	}
	configFile, err := filepath.Abs(filename)
	if err != nil {
		return nil, errors.New("failed to resolve configuration path")
	}
	realConfigFile, _ := filepath.EvalSymlinks(configFile)
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, errors.New("failed to create configuration watcher")
	}
	// Watching the directory preserves notifications across atomic file/symlink replacements.
	if err := watcher.Add(filepath.Dir(configFile)); err != nil {
		watcher.Close()
		return nil, errors.New("failed to watch configuration directory")
	}
	// 符号链接指向其他目录时，直接修改目标文件不会在链接目录产生事件，必须同时监听目标目录。
	if realConfigFile != "" && filepath.Dir(realConfigFile) != filepath.Dir(configFile) {
		if err := watcher.Add(filepath.Dir(realConfigFile)); err != nil {
			watcher.Close()
			return nil, errors.New("failed to watch configuration target directory")
		}
	}

	linkDir := filepath.Dir(configFile)
	// targetDirs 记录链接目录之外额外监听的目标目录。链接可能连续改指向（中途还可能指向一个
	// 坏文件），只凭"上一个目标目录"做清理会把中间那些目录的监听留下来，所以按集合管理。
	targetDirs := make(map[string]struct{})
	if realConfigFile != "" && filepath.Dir(realConfigFile) != linkDir {
		targetDirs[filepath.Dir(realConfigFile)] = struct{}{}
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer watcher.Close()
		// 这里有两个"目标"要分开记：
		//   realConfigFile      当前生效配置对应的真实文件，只在"监听 + 重载"都成功后推进；
		//   attemptedConfigFile 最近一次尝试同步时链接指向的真实文件，无论成败都推进。
		// 判断"链接是否改了指向"必须对比 attemptedConfigFile。如果对比 realConfigFile，
		// 链接一旦指向一个读不了的文件，realConfigFile 不会推进，这个判断就恒为真：
		// 被监听目录里任何文件的任何事件都会触发重载，而重载失败写的错误日志（log1.txt
		// 通常就在同一目录）本身又是一个事件，于是网关自己把自己打满。
		attemptedConfigFile := realConfigFile
		// 目标目录监听失败时的补救状态：记住是哪个目录、最早什么时候再试。
		// 同一目录只报一次错，并按间隔重试，避免"失败 -> 写日志 -> 触发事件 -> 再失败"。
		pendingWatchDir := ""
		var pendingWatchRetryAt time.Time
		// 补加监听必须由定时器自己驱动，不能只等被监听目录的下一个事件：
		// Add 失败后旧目录可能再也不会有事件（ConfigMap 轮换后旧目录已被删除），
		// 那样到了 pendingWatchRetryAt 也不会重试，新目录里的直写修复永远收不到，
		// 配置/授权策略长期停留旧值。
		var watchRetryTimer *time.Timer
		var watchRetryC <-chan time.Time
		defer func() {
			if watchRetryTimer != nil {
				watchRetryTimer.Stop()
			}
		}()
		armWatchRetry := func() {
			if pendingWatchDir == "" || watchRetryC != nil {
				return
			}
			delay := time.Until(pendingWatchRetryAt)
			if delay < 0 {
				delay = 0
			}
			watchRetryTimer = time.NewTimer(delay)
			watchRetryC = watchRetryTimer.C
		}

		// syncConfig 先监听新目标目录再重载；文件系统事件与 watcher 错误补读共用，
		// 保证丢事件后监听与配置不停在旧值。
		syncConfig := func() {
			currentConfigFile, _ := filepath.EvalSymlinks(configFile)
			attemptedConfigFile = currentConfigFile
			// 先加监听再重载：新文件暂为坏 YAML 时重载会失败，但新目录的
			// 直写修复事件仍必须可达，否则配置/授权策略永久停留旧值。
			newRealDir := ""
			if currentConfigFile != "" {
				newRealDir = filepath.Dir(currentConfigFile)
			}
			watchOK := true
			if newRealDir != "" && newRealDir != linkDir {
				if err := addWatch(watcher, newRealDir); err != nil {
					watchOK = false
					if pendingWatchDir != newRealDir {
						// fsnotify 的错误串只含路径或 errno（inotify 的 ENOSPC 连路径都没有），
						// 不含配置内容，可以原样带出来：现场最常见的原因就是观察数达上限或目录权限。
						logger.Log1.WithFields(map[string]interface{}{
							"error": err,
							"dir":   newRealDir,
						}).Error("failed to watch new configuration target directory")
					}
					pendingWatchDir = newRealDir
					pendingWatchRetryAt = time.Now().Add(watchRetryInterval)
				} else {
					targetDirs[newRealDir] = struct{}{}
				}
			}
			if watchOK {
				pendingWatchDir = ""
			}
			// 排定重试要放在重载之前：重载失败会提前 return，放在末尾就漏掉了
			// "新目录监听没加上 + 新配置又是坏 YAML" 这种最需要重试的组合。
			armWatchRetry()
			if err := ReloadConfig(); err != nil {
				logger.Log1.Error(err)
				return
			}
			// 监听没加上时保留旧的 realConfigFile 和旧目录监听，等 retryPendingWatch 补上后再整体推进。
			if watchOK {
				realConfigFile = currentConfigFile
				// 只保留当前目标目录的监听，其余（包括中途指向过的目录）全部释放。
				for dir := range targetDirs {
					if dir == newRealDir {
						continue
					}
					delete(targetDirs, dir)
					// 目录被删时 fsnotify 已经自动移除了监听（inotify 的 IN_DELETE_SELF、kqueue 的 NOTE_DELETE 同此）。
					// ConfigMap 每次轮换都会删掉旧的时间戳目录，且通常就发生在这个去抖窗口内，
					// 于是 Remove 必然返回 ErrNonExistentWatch——那是正常路径，不是故障，
					// 当成错误记日志会让主部署形态每次更新都刷一条误导性 Error。
					if err := watcher.Remove(dir); err != nil && !errors.Is(err, fsnotify.ErrNonExistentWatch) {
						logger.Log1.WithFields(map[string]interface{}{
							"error": err,
							"dir":   dir,
						}).Error("failed to remove old configuration target directory watch")
					}
				}
			}
			if ctx.Err() == nil && onChange != nil {
				logger.Log1.Info("配置文件发生变化")
				onChange()
			}
		}
		// retryPendingWatch 在监听补加成功后才做一次完整同步（期间目标目录里的直接修改可能已经漏掉）；
		// 补加仍然失败时不写日志、不重载、不回调，只把下次重试时间往后推并重新排定定时器。
		retryPendingWatch := func() {
			if pendingWatchDir == "" {
				return
			}
			if time.Now().Before(pendingWatchRetryAt) {
				// 已排定的定时器可能早于"被后续失败推后的重试时间"到点：
				// armWatchRetry 在定时器已存在时不重排，所以这里必须自己补一次，
				// 否则 watchRetryC 已置空、又没人再排定，补加监听就永久停摆了。
				armWatchRetry()
				return
			}
			if err := addWatch(watcher, pendingWatchDir); err != nil {
				pendingWatchRetryAt = time.Now().Add(watchRetryInterval)
				// 触发过的定时器要丢掉再重排，否则 armWatchRetry 会因 watchRetryC 非空而跳过
				if watchRetryTimer != nil {
					watchRetryTimer.Stop()
				}
				watchRetryC = nil
				armWatchRetry()
				return
			}
			targetDirs[pendingWatchDir] = struct{}{}
			pendingWatchDir = ""
			syncConfig()
		}
		// 去抖：一次保存通常带来一串事件（编辑器先写临时文件再改名、ConfigMap 更新连续换两个链接），
		// 逐个事件重载会让各插件在几毫秒内反复初始化，还可能读到只写了一半的文件。
		// 做法是第一个相关事件到达时启动定时器，窗口内的后续事件并入同一次同步。
		// 定时器不随新事件顺延：从变更到生效的延迟因此有上限（watchDebounce），
		// 持续不断的事件也不会把重载一直往后推。
		var debounce *time.Timer
		var debounceC <-chan time.Time
		defer func() {
			if debounce != nil {
				debounce.Stop()
			}
		}()
		scheduleSync := func() {
			if debounceC != nil {
				return // 已有一次同步在等待，本次事件并入它
			}
			debounce = time.NewTimer(watchDebounce)
			debounceC = debounce.C
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-debounceC:
				// 置空后下一批事件才能重新启动定时器；nil channel 在 select 里永不就绪
				debounceC = nil
				if ctx.Err() != nil {
					return
				}
				syncConfig()
			case <-watchRetryC:
				// 置空后失败的重试才能重新排定；补加成功时 syncConfig 会清掉 pendingWatchDir
				watchRetryC = nil
				if ctx.Err() != nil {
					return
				}
				retryPendingWatch()
			case event, ok := <-watcher.Events:
				if !ok || ctx.Err() != nil {
					return
				}
				currentConfigFile, _ := filepath.EvalSymlinks(configFile)
				cleanName := filepath.Clean(event.Name)
				// 链接本身、当前生效的目标文件、最近一次尝试过的目标文件，三者任一变化都要同步。
				// 第三项不能省：链接指向坏文件后重载失败，用户随后直接改那个文件来修复，
				// 事件里的文件名只和 attemptedConfigFile 相等。
				isConfigPath := cleanName == configFile ||
					(realConfigFile != "" && cleanName == realConfigFile) ||
					(attemptedConfigFile != "" && cleanName == attemptedConfigFile)
				fileChanged := isConfigPath &&
					event.Has(fsnotify.Write|fsnotify.Create|fsnotify.Rename|fsnotify.Remove)
				// A ConfigMap switches its symlink target via another entry in the same directory.
				linkChanged := currentConfigFile != "" && currentConfigFile != attemptedConfigFile
				if !fileChanged && !linkChanged {
					retryPendingWatch()
					continue
				}
				scheduleSync()
			case err, ok := <-watcher.Errors:
				if !ok {
					return
				}
				logger.Log1.WithField("error", err).Error("configuration watcher error")
				// 报错可能伴随事件丢失（如队列溢出），主动补读一次并对齐监听，
				// 避免最后一次变更丢失后无新事件就永远停留旧配置。
				if ctx.Err() == nil {
					scheduleSync()
				}
			}
		}
	}()
	return done, nil
}

func GetAuthClientConfig() *v1.AuthClientConfig {
	mu.RLock()
	defer mu.RUnlock()
	auth := &v1.AuthClientConfig{
		ClientID: FirstNonEmpty(
			viper.GetString("auth.clientID"),
			viper.GetString("client.client_id"), // 兼容旧版本
		),
		ClientSecret: FirstNonEmpty(
			viper.GetString("auth.clientSecret"),
			viper.GetString("client.client_secret"), // 兼容旧版本
		),
		OpenAPIHost: FirstNonEmpty(
			viper.GetString("auth.openAPIHost"),
			"https://api.dingtalk.com",
		),
		Proxy: FirstNonEmpty(
			viper.GetString("auth.proxy"),
			viper.GetString("client.proxy"),
		),
	}
	return auth
}

// GetTimeoutConfig 读取超时配置；未配置时返回内置默认值。
// 每次调用都重新读取，因此配置文件热更新后即刻生效。
func GetTimeoutConfig() *v1.TimeoutConfig {
	mu.RLock()
	defer mu.RUnlock()
	conf := &v1.TimeoutConfig{
		DBMS: viper.GetInt("timeout.db_ms"),
	}
	conf.Complete()
	return conf
}

func FirstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
