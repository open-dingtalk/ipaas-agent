package ui

import (
	"bytes"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
)

// Log1 挂着 PtermHook，同时把日志写进 log1.txt。logrus 的顺序是"先跑钩子，再写输出"，
// 所以钩子里一旦退出进程，导致退出的那条 Fatal 就进不了文件。
//
// 这条用例守的就是这件事：钩子不能自己退出。回退到调用 pterm 的 logger.Fatal 时，
// 测试进程会在这里被 os.Exit(1) 直接带走。
func TestPtermHookFatalReachesLogOutput(t *testing.T) {
	var output bytes.Buffer
	exitCode := -1

	log := logrus.New()
	log.SetReportCaller(true) // 与 Log1 一致，钩子里会读 entry.Caller
	log.SetOutput(&output)
	log.SetFormatter(&logrus.TextFormatter{DisableColors: true})
	log.AddHook(&PtermHook{})
	log.ExitFunc = func(code int) { exitCode = code }

	log.WithField("reason", "bad-config").Fatal("加载配置文件出错")

	if exitCode != 1 {
		t.Fatalf("Fatal 之后应由 logrus 以退出码 1 结束进程，实际 ExitFunc 收到 %d", exitCode)
	}
	if got := output.String(); !strings.Contains(got, "加载配置文件出错") || !strings.Contains(got, "level=fatal") || !strings.Contains(got, "bad-config") {
		t.Fatalf("Fatal 这条记录没有写进日志输出:\n%s", got)
	}
}

// 其余级别照常经过钩子，且不影响写入。
func TestPtermHookOtherLevelsStillWritten(t *testing.T) {
	var output bytes.Buffer
	log := logrus.New()
	log.SetReportCaller(true)
	log.SetLevel(logrus.DebugLevel)
	log.SetOutput(&output)
	log.SetFormatter(&logrus.TextFormatter{DisableColors: true})
	log.AddHook(&PtermHook{})

	log.Debug("debug-line")
	log.Info("info-line")
	log.Warn("warn-line")
	log.WithField("k", "v").Error("error-line")

	got := output.String()
	for _, want := range []string{"debug-line", "info-line", "warn-line", "error-line"} {
		if !strings.Contains(got, want) {
			t.Fatalf("缺少 %s:\n%s", want, got)
		}
	}
}
