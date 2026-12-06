package plugins

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"github.com/open-dingtalk/dingtalk-stream-sdk-go/payload"
	"github.com/open-dingtalk/ipaas-agent/pkg/logger"
	v1 "github.com/open-dingtalk/ipaas-agent/pkg/plugins/v1"
)

type Plugin interface {
	Init() error
	// HandleMessage(ctx context.Context, df *payload.DataFrame) (*payload.DataFrameResponse, error)
	HandleMessage(ctx context.Context, df *v1.DFWrap) (*payload.DataFrameResponse, error)
	Close() error
}

// 回调消息的响应
// github.com/open-dingtalk/dingtalk-stream-sdk-go@v0.9.0/plugin/plugin_handler.go
type CallbackResponse v1.CallbackResponse

type PluginManager struct {
	plugins map[string]Plugin
	// 启动时 Init 失败的插件保留在此，热重载时重试注册，避免配置修复后只能重启进程
	pending map[string]Plugin
	mu      sync.RWMutex
}

func NewPluginManager() *PluginManager {
	return &PluginManager{
		plugins: make(map[string]Plugin),
		pending: make(map[string]Plugin),
	}
}

func (pm *PluginManager) ReloadConfig() error {
	// 快照后释放锁再 Init：插件内部用自身锁原子替换配置，失败保留旧配置
	pm.mu.RLock()
	snapshot := make(map[string]Plugin, len(pm.plugins))
	for name, plugin := range pm.plugins {
		snapshot[name] = plugin
	}
	pending := make(map[string]Plugin, len(pm.pending))
	for name, plugin := range pm.pending {
		pending[name] = plugin
	}
	pm.mu.RUnlock()

	var firstErr error
	for name, plugin := range snapshot {
		if err := plugin.Init(); err != nil {
			logger.Log1.Errorf("重新初始化插件 %s 失败（保留旧配置）: %v", name, err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	// 启动时 Init 失败未注册的插件：配置修复后借热重载重试注册
	for name, plugin := range pending {
		if err := plugin.Init(); err != nil {
			logger.Log1.Errorf("重试初始化插件 %s 仍失败（继续跳过注册）: %v", name, err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		pm.mu.Lock()
		pm.plugins[name] = plugin
		delete(pm.pending, name)
		pm.mu.Unlock()
		logger.Log1.WithField("plugin", name).Info("插件重试初始化成功，已注册")
	}
	return firstErr
}

// PendingPlugins 返回初始化失败、尚未注册的插件名（按字典序）。
// 这些插件此刻收不到任何请求，调用方据此提示用户，而不是笼统地报告"初始化成功"。
func (pm *PluginManager) PendingPlugins() []string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	names := make([]string, 0, len(pm.pending))
	for name := range pm.pending {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// GetPlugin 加锁读取单个插件，避免裸读 map 与热加载注册竞态
func (pm *PluginManager) GetPlugin(name string) (Plugin, bool) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	plugin, exists := pm.plugins[name]
	return plugin, exists
}

func (pm *PluginManager) LoadPlugins() error {
	// Init 失败的插件不注册：避免半初始化插件对外提供服务；其余插件照常加载，进程不退出。
	// 失败插件保留在 pending，热重载（ReloadConfig）时重试注册。
	load := func(name string, p Plugin) {
		if err := p.Init(); err != nil {
			logger.Log1.Errorf("初始化插件 %s 失败（跳过注册，热重载时重试，其余插件不受影响）: %v", name, err)
			pm.mu.Lock()
			pm.pending[name] = p
			pm.mu.Unlock()
			return
		}
		pm.RegisterPlugin(name, p)
	}

	// 1. http 插件
	httpPlugin := NewHTTPPlugin()
	httpPlugin.pm = pm
	load(httpPlugin.Name, httpPlugin)

	// 2. 版本管理插件
	versionPlugin := NewVersionPlugin()
	load(versionPlugin.Name, versionPlugin)

	// 3. 旧 mysql 插件
	proxyMySQLPlugin := NewProxyMySQLPlugin()
	load(proxyMySQLPlugin.Name, proxyMySQLPlugin)

	// 4. 新 mysql 插件
	mysqlPlugin := NewMySQLPlugin()
	load(mysqlPlugin.Name, mysqlPlugin)

	// 5. ms sql 插件
	mssqlPlugin := NewMSSQLPlugin()
	load(mssqlPlugin.Name, mssqlPlugin)

	// 6. pg sql 插件
	pgsqlPlugin := NewPGSQLPlugin()
	load(pgsqlPlugin.Name, pgsqlPlugin)

	// 7. oracle db 插件
	oracleDBPlugin := NewOracleDBPlugin()
	load(oracleDBPlugin.Name, oracleDBPlugin)

	return nil
}

func (pm *PluginManager) RegisterPlugin(name string, plugin Plugin) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	pm.plugins[name] = plugin
	logger.Log1.WithField("plugin", name).Info("插件已注册")
}

func (pm *PluginManager) HandleMessage(ctx context.Context, df *payload.DataFrame) (*payload.DataFrameResponse, error) {
	// 根据消息类型选择对应的插件处理
	dfWrap := &v1.DFWrap{
		DataFrame: df,
	}
	pluginName := dfWrap.GetPluginName()
	pm.mu.RLock()
	plugin, exists := pm.plugins[pluginName]
	pm.mu.RUnlock()
	if !exists {
		return nil, fmt.Errorf("未找到对应的插件: %s", pluginName)
	}
	// event.NewSuccessResponse()
	return plugin.HandleMessage(ctx, dfWrap)
}

func (pm *PluginManager) CloseAll() {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	for name, plugin := range pm.plugins {
		err := plugin.Close()
		if err != nil {
			logger.Log1.Errorf("关闭插件 %s 失败: %v", name, err)
		}
	}
}
