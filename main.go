package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/judwhite/go-svc"
	StreamClientLogger "github.com/open-dingtalk/dingtalk-stream-sdk-go/logger"
	"github.com/open-dingtalk/ipaas-agent/pkg/client"
	"github.com/open-dingtalk/ipaas-agent/pkg/config"
	"github.com/open-dingtalk/ipaas-agent/pkg/plugins"
	"github.com/open-dingtalk/ipaas-agent/pkg/ui"
	"github.com/sirupsen/logrus"

	"github.com/open-dingtalk/ipaas-agent/pkg/buildinfo"
	"github.com/open-dingtalk/ipaas-agent/pkg/logger"
)

type program struct {
	cli    *client.Client
	ctx    context.Context
	cancel context.CancelFunc
}

func (p *program) Init(env svc.Environment) error {
	// 初始化日志
	// logger.InitLogger()
	// 打印版本信息
	logger.Log1.WithFields(logrus.Fields{
		"buildTime": buildinfo.BuildTime,
		"gitCommit": buildinfo.GitCommit,
		"version":   buildinfo.Version,
	}).Info("启动程序")

	StreamClientLogger.SetLogger(logger.Log2)

	// 读取配置文件
	err := config.LoadConfig()
	if err != nil {
		logger.Log1.Fatal("加载配置文件出错: ", err)
		return err
	}

	// 初始化UI
	ui.InitUI()

	// 初始化插件
	pluginManager := plugins.NewPluginManager()
	err = pluginManager.LoadPlugins()
	if err != nil {
		logger.Log1.Fatalf("加载插件失败: %v", err)
		return err
	}

	// 初始化客户端
	p.ctx, p.cancel = context.WithCancel(context.Background())

	// 配置监听必须在建连之前注册：建连最多要等 50 秒，而 startConfigWatcher 只对事件作出反应、
	// 启动时不做一次同步。放在建连之后的话，这段窗口里发生的配置轮换会被永久错过——
	// K8s 每次更新 ConfigMap 都会把软链指向新的时间戳目录，错过的内容包括
	// auth.<库名>.allow_remote 这类安全开关，之后除非再改一次配置都不会生效。
	if err := config.WatchConfig(p.ctx, func() {
		// 每个插件失败的具体原因 ReloadConfig 内部已经逐条记过，这里只负责给出总的结论：
		// 不能在有插件没用上新配置时仍然只留一句"配置文件已更新"，那会让人以为改动已经生效。
		if err := pluginManager.ReloadConfig(); err != nil {
			logger.Log1.WithField("pending", strings.Join(pluginManager.PendingPlugins(), ",")).
				Error("配置文件已更新，但有插件未能应用新配置（已注册的沿用旧配置，未注册的继续停用），原因见上方日志")
			return
		}
		logger.Log1.Info("配置文件已更新，所有插件已应用新配置")
	}); err != nil {
		// 监听失败意味着配置/授权策略永远停留在启动值，必须中止启动而非报告成功
		return fmt.Errorf("监听配置文件失败: %w", err)
	}

	p.cli = client.NewClient(config.GetAuthClientConfig(), pluginManager)
	err = p.cli.Connect(p.ctx)
	connected := err == nil
	if !connected {
		// 这里不退出进程：网络抖动、代理未就绪、凭证下发延迟都会让第一次建连失败，
		// 而 Connect 已经在后台按退避继续重试，退出反而要人工重启才能恢复。
		logger.Log1.WithField("error", err).Error("首次连接服务器失败，网关保持运行并在后台重试")
	}

	// 初始化失败的插件没有注册，发给它的请求会直接报"未找到对应的插件"。
	// 这种情况下不能显示"初始化成功"，要把停用的是哪些插件说出来。
	pending := pluginManager.PendingPlugins()
	if len(pending) > 0 {
		ui.UpdateUIError(fmt.Sprintf("以下插件初始化失败、暂未启用: %s。原因见 log1.txt，修正配置文件后会自动重试，无需重启",
			strings.Join(pending, ", ")))
	}
	if !connected {
		ui.UpdateUIError("初始化完成，与服务器的连接将在后台重试")
	}
	if connected && len(pending) == 0 {
		ui.UpdateUISuccess("初始化成功")
	}

	return nil
}

func (p *program) Start() error {
	// 启动服务
	go func() {
		<-p.ctx.Done()
		// 在这里处理上下文取消后的清理工作
	}()
	return nil
}

func (p *program) Stop() error {
	// 停止服务
	if p.cli != nil {
		p.cli.Disconnect()
	}
	// 取消上下文
	if p.cancel != nil {
		p.cancel()
	}
	return nil
}

func main() {
	prg := &program{}
	if err := svc.Run(prg); err != nil {
		logger.Log1.Fatalf("服务运行出错: %v", err)
	}
}
