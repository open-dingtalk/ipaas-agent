package ui

import (
	"sync"
	"time"

	"github.com/pterm/pterm"
	"github.com/sirupsen/logrus"
)

var (
	headerArea *pterm.AreaPrinter
	once       sync.Once
	title      string = "IPaaS 本地网关"
)

type PtermHook struct{}

type SQLSpinner struct {
	*pterm.SpinnerPrinter
	StartTime time.Time
}

func InitUI() {
	once.Do(func() {
		// 创建持久显示的区域
		headerArea, _ = pterm.DefaultArea.Start()

		// 更新头部区域
		updateHeader()

		pterm.Println() // 为内容留出空间
	})
}

func updateHeader() {
	var headerContent string

	// 渲染头部
	header := pterm.DefaultHeader.WithBackgroundStyle(pterm.NewStyle(pterm.BgLightBlue)).WithFullWidth()
	headerStr := header.Sprint(title)

	headerContent = headerStr

	// 更新区域内容
	headerArea.Update(headerContent)
}

func UpdateUISuccess(message string) {
	// updateHeader() // 重新渲染头部
	pterm.Success.Println(message)
}

func UpdateUIError(message string) {
	pterm.Error.Println(message)
}

func (hook *PtermHook) Levels() []logrus.Level {
	return logrus.AllLevels
}

func (hook *PtermHook) Fire(entry *logrus.Entry) error {
	message := entry.Message
	fields := entry.Data
	// 将 logrus fields 转换为字符串切片
	var args []interface{}
	for k, v := range fields {
		args = append(args, k, v)
	}
	logger := pterm.DefaultLogger.
		WithLevel(pterm.LogLevelTrace)
	switch entry.Level {
	case logrus.InfoLevel:
		logger.Info(message, logger.Args(args...))
	case logrus.WarnLevel:
		logger.Warn(message, logger.Args(args...))
	case logrus.ErrorLevel:
		logger.Error(message, logger.Args(args...), logger.Args("caller", entry.Caller.Function))
	case logrus.FatalLevel, logrus.PanicLevel:
		// 不能调 pterm 的 logger.Fatal：它打印完会直接 os.Exit(1)。而 logrus 是先跑钩子、
		// 再把这条日志写进输出（log1.txt），在钩子里退出，文件里就永远留不下导致进程退出的那条记录。
		// 这里只负责在控制台上显示，退出交给 logrus 自己在写完文件之后做。
		logger.Error(message, logger.Args(args...), logger.Args("caller", entry.Caller.Function), logger.Args("level", entry.Level.String()))
	case logrus.DebugLevel:
		logger.Debug(message, logger.Args(args...))
	default:
		logger.Info(message)
	}
	return nil
}

func StartSpinner(message string) *pterm.SpinnerPrinter {
	pterm.DefaultSpinner.RemoveWhenDone = true
	spinner, _ := pterm.DefaultSpinner.Start(message)
	return spinner
}
