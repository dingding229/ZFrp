// 命令 zfrp：server 运行面板，agent 运行节点程序。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/dingding229/ZFrp/backend/internal/agent"
	"github.com/dingding229/ZFrp/backend/internal/agent/link"
	"github.com/dingding229/ZFrp/backend/internal/app"
	"github.com/dingding229/ZFrp/backend/internal/config"
	"github.com/dingding229/ZFrp/backend/internal/logging"
	"github.com/dingding229/ZFrp/backend/internal/version"
)

const usage = `用法：zfrp <命令>

命令：
  server    运行管理面板
  agent     运行节点程序，管理本机的 frps/frpc
  version   显示版本

所有选项通过环境变量设置，见 docs/architecture.md。
`

// exitNeedsEnrollment 告诉服务管理器不要反复重启：没有新的注册码，重试不会成功。
const exitNeedsEnrollment = 78

func main() {
	if len(os.Args) != 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "server":
		err = runServer(ctx)
	case "agent":
		err = runAgent(ctx)
	case "version":
		fmt.Printf("zfrp %s (%s)，frp 基准版本 %s\n", version.Version, version.Commit, version.BaselineFRP)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：", err)
		if errors.Is(err, link.ErrNeedsEnrollment) {
			os.Exit(exitNeedsEnrollment)
		}
		os.Exit(1)
	}
}

func runServer(ctx context.Context) error {
	cfg, err := config.LoadServer(os.Getenv)
	if err != nil {
		return err
	}
	log, err := newLogger(cfg.LogLevel)
	if err != nil {
		return err
	}
	for {
		if err := app.Run(ctx, cfg, log); !errors.Is(err, app.ErrRestart) {
			return err
		}
		log.Info("正在重新启动")
	}
}

func runAgent(ctx context.Context) error {
	cfg, err := config.LoadAgent(os.Getenv)
	if err != nil {
		return err
	}
	log, err := newLogger(cfg.LogLevel)
	if err != nil {
		return err
	}
	return agent.Run(ctx, cfg, log)
}

func newLogger(level string) (*slog.Logger, error) {
	return logging.New(os.Stdout, level)
}
