// 命令 zfrp：server 运行面板，agent 运行节点程序。
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/dingding229/ZFrp/backend/internal/agent"
	"github.com/dingding229/ZFrp/backend/internal/agent/link"
	"github.com/dingding229/ZFrp/backend/internal/app"
	"github.com/dingding229/ZFrp/backend/internal/backup"
	"github.com/dingding229/ZFrp/backend/internal/config"
	"github.com/dingding229/ZFrp/backend/internal/logging"
	"github.com/dingding229/ZFrp/backend/internal/version"
)

const usage = `用法：zfrp <命令>

命令：
  server    运行管理面板
  agent     运行节点程序，管理本机的 frps/frpc
  version   显示版本
  restore-offline <归档> [口令文件]   面板停止时离线恢复；不指定文件则从标准输入读取

所有选项通过环境变量设置，见 docs/architecture.md。
`

// exitNeedsEnrollment 告诉服务管理器不要反复重启：没有新的注册码，重试不会成功。
const exitNeedsEnrollment = 78

func main() {
	if len(os.Args) < 2 || (os.Args[1] != "restore-offline" && len(os.Args) != 2) {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "server":
		err = runServer(ctx)
	case "restore-offline":
		err = runOfflineRestore(ctx, os.Args[2:])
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

// The app integration owner supplies the same instance, release and alert
// callbacks as online recovery. Until then the command fails closed.
var offlineRestoreHooks backup.RestoreHooks

func runOfflineRestore(ctx context.Context, args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return errors.New("用法：zfrp restore-offline <归档> [口令文件]")
	}
	cfg, err := config.LoadServer(os.Getenv)
	if err != nil {
		return err
	}
	var input io.Reader = os.Stdin
	if len(args) == 1 {
		st, err := os.Stdin.Stat()
		if err != nil {
			return errors.New("无法读取标准输入")
		}
		if st.Mode()&os.ModeCharDevice != 0 {
			null, err := os.Stat(os.DevNull)
			if err != nil || !os.SameFile(st, null) {
				return errors.New("离线恢复不从交互终端读取口令；请重定向私有口令文件，或为本机归档重定向空输入")
			}
		}
		stop := context.AfterFunc(ctx, func() { _ = os.Stdin.Close() })
		defer stop()
	}
	if len(args) == 2 {
		st, err := os.Lstat(args[1])
		if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o077 != 0 {
			return errors.New("口令文件必须是私有常规文件")
		}
		f, err := os.Open(args[1])
		if err != nil {
			return errors.New("无法读取口令文件")
		}
		defer f.Close()
		input = f
	}
	if err := backup.RestoreOffline(ctx, cfg.DataDir, args[0], input, offlineRestoreHooks); err != nil {
		return err
	}
	fmt.Fprintln(os.Stdout, "已离线恢复。启动面板后重新登录并检查设备凭证及进行中的操作；若原库无法读取，节点需要重新注册。确认后可停机清理数据目录中的 restore-previous-*。")
	return nil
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
