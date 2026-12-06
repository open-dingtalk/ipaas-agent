package client

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/open-dingtalk/ipaas-agent/pkg/buildinfo"
	"github.com/open-dingtalk/ipaas-agent/pkg/config"
	v1 "github.com/open-dingtalk/ipaas-agent/pkg/config/v1"
	"github.com/open-dingtalk/ipaas-agent/pkg/logger"
	"github.com/open-dingtalk/ipaas-agent/pkg/plugins"
	"github.com/open-dingtalk/ipaas-agent/pkg/sysinfo"
	"github.com/open-dingtalk/ipaas-agent/pkg/ui"

	"github.com/open-dingtalk/dingtalk-stream-sdk-go/client"
	sdkLogger "github.com/open-dingtalk/dingtalk-stream-sdk-go/logger"
	"github.com/open-dingtalk/dingtalk-stream-sdk-go/payload"
)

const (
	// 钉钉回调 topic
	callbackTopic = "/v1.0/ipaas/proxy/callback"
	// WebSocket 层空闲心跳间隔。SDK 默认 120s，穿过 NAT/防火墙时容易被静默掐断，
	// 这里压到 30s。
	keepAliveIdle = 30 * time.Second
	// 启动期建连失败后的重试间隔
	initialRetryInterval = 2 * time.Second
	maxRetryInterval     = time.Minute
)

// connectTimeout 是单次建连（取接入点 + WebSocket 握手）的总时限。
//
// SDK 的 Start 只在"取接入点"这一步自带 5 秒超时；WebSocket 握手的 45 秒超时只有直连时才有，
// 一旦配置了代理，SDK 用的是不带握手超时的拨号器，此时只有 ctx 自带期限才会给连接设读写期限。
// 没有这个时限的话，代理接受了 CONNECT 却迟迟不转发，Start 就永远不返回：
// 首次建连会卡住整个服务的启动，后台重试则无声无息地停在那里。
//
// 取 50 秒 = 5 秒（取接入点）+ 45 秒（握手），与直连时 SDK 自身的上限一致，
// 所以直连的行为不变，只是让走代理的路径也有同样的上限。
// 声明成变量是为了让测试能把它调小。
var connectTimeout = 50 * time.Second

// livenessProbeInterval 是连接建立之后的探活间隔。
//
// SDK 的自动重连已关闭（见 start 里的 WithAutoReconnect），掉线只能由守护循环发现。
// 静默断链最迟在 keepAliveIdle + 5 秒（心跳等不到 pong）后被 SDK 摘掉连接，
// 再加最多一个探活间隔、以及重连退避的首个 2 秒才开始重连，所以这个值直接影响恢复时延。
// 探活本身不发起网络请求（见 alive），5 秒一次的空转开销可以忽略。
// 声明成变量是为了让测试能把它调小。
var livenessProbeInterval = 5 * time.Second

type Client struct {
	conf          *v1.AuthClientConfig
	pluginManager *plugins.PluginManager
	streamClient  *client.StreamClient
	// announcedProxy 记录上一次写进日志的代理（脱敏后的形式），用来保证"使用代理"
	// 只在首次出现或发生变化时提示一次，而不是每次重试都刷一条。
	announcedProxy string
	mu             sync.Mutex
}

func NewClient(conf *v1.AuthClientConfig, pm *plugins.PluginManager) *Client {
	return &Client{
		conf:          conf,
		pluginManager: pm,
	}
}

// Connect 建立与钉钉开放平台的连接。
//
// 首次建连失败时不会放弃：网络抖动、代理未就绪、凭证下发延迟都会让启动期的第一次建连失败。
// 此时把错误返回给调用方用于提示，同时在后台按退避持续重试，避免整个网关因此退出。
// 不论首次成功与否，连上之后都由 supervise 持续守护（SDK 的自动重连已关闭）。
func (c *Client) Connect(ctx context.Context) error {
	// 注册日志Logger
	sdkLogger.SetLogger(logger.Log2)

	err := c.start(ctx)
	if err == nil {
		go c.supervise(ctx)
		return nil
	}
	go c.retryUntilConnected(ctx)
	return err
}

// start 按当前配置新建一个 StreamClient 并建连，成功后替换掉旧实例。
//
// 失败时只返回错误、不写日志：首次失败由调用方（main）提示一次，
// 后台重试的失败由 retryUntilConnected 按降噪规则决定写不写，避免同一次失败写两三条。
func (c *Client) start(ctx context.Context) error {
	auth := config.GetAuthClientConfig()
	// 先校验代理再建连。配置每次都重新读取，所以用户改对 auth.proxy 后，
	// 下一轮重试就会带着新值再试，不需要重启。
	proxy, err := parseProxy(auth.Proxy)
	if err != nil {
		return err
	}
	// 服务端「活跃终端」弹窗从 extras.hostname / extras.osVersion 取
	// 终端标识与操作系统，注册时必须上报，否则页面两列为空。
	// version 一并上报：弹窗「网关版本」列目前前端写死 1.0.0，
	// 服务端 flow 与前端改读 extras.version 后即可显示真实版本（登记延后）。
	options := []client.ClientOption{
		client.WithAppCredential(client.NewAppCredentialConfig(auth.ClientID, auth.ClientSecret)),
		client.WithOpenApiHost(auth.OpenAPIHost),
		client.WithExtras(map[string]string{
			"hostname":  sysinfo.Hostname(),
			"osVersion": sysinfo.OSVersion(),
			"version":   buildinfo.Version,
		}),
		client.WithKeepAlive(keepAliveIdle),
		// 关掉 SDK 的自动重连，改由 supervise 带期限地重连。
		// SDK 重连时传的是没有期限的 lifecycleCtx，而走代理时它用的拨号器不带握手超时
		// （gorilla 那个 45 秒默认值只作用于直连路径），代理接受了 CONNECT 却不转发时
		// 重连会永远挂在那里：进程看着正常、云端一直离线，日志里连一条失败都没有。
		client.WithAutoReconnect(false),
	}
	if proxy.address != "" {
		options = append(options, client.WithProxy(proxy.address))
	}
	c.announceProxy(proxy.display)

	streamClient := client.NewStreamClient(options...)
	// 注册事件类型的处理函数 callback 是 goroutin
	streamClient.RegisterCallbackRouter(callbackTopic, c.handleServerMessage)

	// connectCtx 只约束建连阶段：SDK 在 Start 返回前就会取消它自己派生的建连 ctx，
	// 握手完成后 WebSocket 库也会清掉连接上的读写期限，所以这里超时到期或 cancel
	// 都不会影响已经建好的长连接。
	connectCtx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	if err := streamClient.Start(connectCtx); err != nil {
		// 是我们加的时限到期（而不是进程在退出）时，把原因说清楚，
		// 否则日志里只有一句没头没尾的 "context deadline exceeded"。
		if ctx.Err() == nil && errors.Is(connectCtx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("建连超过 %s 仍未完成（网络或代理无响应）: %w", connectTimeout, err)
		}
		return err
	}
	// 建连成功时进程可能已经在退出了，这条连接要立刻关掉，不能留给后台
	if err := ctx.Err(); err != nil {
		logger.Log1.Info("建连成功但进程正在退出，立即关闭连接")
		streamClient.Close()
		return err
	}

	c.mu.Lock()
	c.conf = auth
	c.streamClient = streamClient
	c.mu.Unlock()
	logger.Log1.Info("成功连接到服务器")
	return nil
}

// announceProxy 在代理设置首次出现或发生变化时写一条日志。
// 传入的必须是 parseProxy 给出的脱敏形式（协议://主机[:端口]），原始地址可能带账号密码。
func (c *Client) announceProxy(display string) {
	c.mu.Lock()
	previous := c.announcedProxy
	c.announcedProxy = display
	c.mu.Unlock()

	if display == previous {
		return
	}
	if display == "" {
		// 不说"直连"：auth.proxy 留空时 SDK 仍会读取 HTTPS_PROXY 等环境变量。
		logger.Log1.Info("auth.proxy 已清空，不再使用配置文件里的代理")
		return
	}
	logger.Log1.WithField("proxy", display).Info("使用代理连接钉钉开放平台")
}

// retryUntilConnected 指数退避地重试建连，直到成功或 ctx 结束；成功之后接着守护这条连接。
//
// 重试不设次数上限：凭证写错、代理没起来这类问题，用户改对配置后下一轮就能自愈
// （start 每次都重新读配置）。代价是永久性错误会一直重试下去，所以失败日志要降噪，
// 规则见 shouldLogRetryFailure。
func (c *Client) retryUntilConnected(ctx context.Context) {
	began := time.Now()
	attempts, connected := retryLoop(ctx, initialRetryInterval, maxRetryInterval, c.alive, c.start,
		func(attempt int, err error, next time.Duration) {
			logRetryFailure(attempt, err, next,
				"与服务器的连接仍未建立，稍后重试",
				"与服务器的连接长时间未建立，仍在后台重试（此后约每 %d 次失败提示一次）；"+
					"请检查 auth.clientID / auth.clientSecret、网络以及 auth.proxy 是否正确，改对配置后会自动恢复")
		})

	if !connected {
		if ctx.Err() != nil {
			logger.Log1.Info("退出连接重试")
		}
		return
	}
	// 启动时界面上留的是"连接将在后台重试"，这里要明确告诉用户已经恢复。
	logger.Log1.WithFields(map[string]interface{}{
		"attempts": attempts,
		"elapsed":  time.Since(began).Round(time.Second).String(),
	}).Info("重试后已成功连接到服务器")
	ui.UpdateUISuccess("已连接到服务器")

	c.supervise(ctx)
}

// logRetryFailure 按 shouldLogRetryFailure 的降噪规则写一条重试失败日志：
// 前几次逐次写，之后每 retryLogEvery 次写一条并给出排查方向（这条同时会显示在控制台上）。
// 启动期连不上与运行期掉线共用这套规则，只有文案不同。
func logRetryFailure(attempt int, err error, next time.Duration, stillDown, longDown string) {
	if !shouldLogRetryFailure(attempt) {
		return
	}
	entry := logger.Log1.WithFields(map[string]interface{}{
		"attempt":  attempt,
		"retry_in": next.String(),
		"error":    err,
	})
	if attempt <= retryLogVerboseAttempts {
		entry.Warn(stillDown)
		return
	}
	entry.Warnf(longDown, retryLogEvery)
}

// supervise 在连接建立之后持续守护它，直到 ctx 结束。
//
// SDK 的自动重连已经关闭（原因见 start 里的 WithAutoReconnect），掉线后没有任何人会去重连，
// 所以这里定期探活，发现断了就调 start 重连——start 自带 connectTimeout，不会无限期挂着，
// 而且每次重新读配置，改对 auth.proxy / 凭据后不必重启就能恢复。
// 重连的退避与日志降噪沿用启动期那套（2 秒起、上限 1 分钟）。
func (c *Client) supervise(ctx context.Context) {
	for {
		timer := time.NewTimer(livenessProbeInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		if c.alive() {
			continue
		}
		if ctx.Err() != nil {
			return
		}

		logger.Log1.Warn("与服务器的连接已中断，开始重连")
		began := time.Now()
		attempts, connected := retryLoop(ctx, initialRetryInterval, maxRetryInterval, nil, c.start,
			func(attempt int, err error, next time.Duration) {
				logRetryFailure(attempt, err, next,
					"与服务器的连接中断后仍未恢复，稍后重试",
					"与服务器的连接中断后长时间未恢复，仍在后台重试（此后约每 %d 次失败提示一次）；"+
						"请检查网络以及 auth.proxy 是否正确，改对配置后会自动恢复")
			})
		if !connected {
			if ctx.Err() != nil {
				logger.Log1.Info("退出连接守护")
			}
			return
		}
		logger.Log1.WithFields(map[string]interface{}{
			"attempts": attempts,
			"elapsed":  time.Since(began).Round(time.Second).String(),
		}).Info("连接中断后已重新连接到服务器")
		ui.UpdateUISuccess("已连接到服务器")
	}
}

// alive 报告当前这条连接是否还在。
//
// SDK 没有导出连接状态，这里用一个"已取消的 ctx"调 Start 来探：Start 内部先判断 conn 是否为 nil，
// 非 nil 就直接返回 nil（不碰 ctx、不发请求）；为 nil 才会去取接入点，而 ctx 已取消会让那一步
// 立刻失败、不会真的拨号。所以探活既没有网络开销，也不会改动连接状态。
//
// 这依赖 SDK v0.9.2-beta.1 里 start() 的判断顺序（先查 conn 再用 ctx），升级 SDK 时要重新核对。
// 万一顺序变了，后果也只是探活恒判为掉线、每轮多调一次 start，而 start 在已连接时同样是空操作。
func (c *Client) alive() bool {
	c.mu.Lock()
	streamClient := c.streamClient
	c.mu.Unlock()
	if streamClient == nil {
		return false
	}
	probeCtx, cancel := context.WithCancel(context.Background())
	cancel()
	return streamClient.Start(probeCtx) == nil
}

func (c *Client) connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.streamClient != nil
}

func (c *Client) handleServerMessage(ctx context.Context, df *payload.DataFrame) (*payload.DataFrameResponse, error) {
	// 只记录路由元信息，整帧（含凭据/业务数据）不落日志
	logger.Log1.Infof("收到服务器消息: topic=%s messageId=%s", df.GetTopic(), df.GetMessageId())
	response, err := c.pluginManager.HandleMessage(ctx, df)
	if err != nil {
		logger.Log1.WithField("错误", err).Errorf("处理消息失败")
		return nil, err
	}
	return response, nil
}

func (c *Client) Disconnect() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.streamClient != nil {
		c.streamClient.Close()
		c.streamClient = nil
	}
	logger.Log1.Info("已断开与服务器的连接")
	c.pluginManager.CloseAll()
}
