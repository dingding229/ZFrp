// Package agent 是运行在 frps 服务器或 frpc 设备上的程序：连接面板，管理本机 frp 进程。
//
//	link        注册、凭证、WebSocket 连接与重连、命令去重、可靠上报
//	state       本地状态的原子读写
//	supervisor  frp 进程的启动、停止、健康检查与配置切换（O2）
//	frpbin      下载、校验与存放各版本 frp（O2）
//	frplog      日志读取与脱敏（O3）
//	collector   从 frps 本地接口采集流量（S3）
package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"sync"

	"github.com/dingding229/ZFrp/backend/internal/agent/link"
	"github.com/dingding229/ZFrp/backend/internal/agent/state"
	"github.com/dingding229/ZFrp/backend/internal/config"
	"github.com/dingding229/ZFrp/backend/internal/id"
	"github.com/dingding229/ZFrp/backend/internal/version"
)

// Run 运行 agent 直到 ctx 取消。
func Run(ctx context.Context, cfg config.Agent, log *slog.Logger) error {
	unlock, err := lockAgentDir(ctx, cfg.StateDir, log)
	if err != nil {
		return err
	}
	defer unlock()
	dir, err := state.Open(cfg.StateDir)
	if err != nil {
		return err
	}
	hostname, err := os.Hostname()
	if err != nil {
		log.Warn("读取主机名失败", "error", err)
	}
	l, err := link.New(link.Options{Log: log.With("module", "link"), Dir: dir, PanelURL: cfg.PanelURL, EnrollCode: cfg.EnrollCode,
		Hostname: hostname, OS: runtime.GOOS, Arch: runtime.GOARCH, Version: version.Version, BootID: id.New("boot")})
	if err != nil {
		return err
	}
	components, err := newComponents(dir, log)
	if err != nil {
		return err
	}
	for _, c := range components {
		c.Register(l)
	}
	log.Info("agent 已启动", "panel", cfg.PanelURL.Host, "version", version.Version)
	return run(ctx, log, l, components, hasInstances(dir))
}

// hasInstances 判断本机是否有面板下发过的实例。读取失败时按有处理：宁可多运行，也不误停隧道。
func hasInstances(dir state.Dir) bool {
	entries, err := os.ReadDir(dir.Path("instances"))
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			return true
		}
	}
	return false
}

// run 并行运行连接与各项功能；任意一项功能出错则全部停止。
// 无法接入面板时，已有实例的设备继续运行 frp；没有实例则退出，让安装者立即看到原因。
func run(ctx context.Context, log *slog.Logger, l *link.Link, components []Component, keepRunning bool) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	for _, c := range components {
		wg.Go(func() {
			if err := c.Run(ctx); err != nil && ctx.Err() == nil {
				cancel(fmt.Errorf("%T: %w", c, err))
			}
		})
	}
	wg.Go(func() {
		if err := l.Run(ctx); err != nil {
			if keepRunning && ctx.Err() == nil {
				log.Error("无法接入面板，本机的 frp 继续运行；处理后请重启 agent", "error", err)
				return
			}
			cancel(err)
		}
	})
	<-ctx.Done()
	wg.Wait()
	if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) {
		return cause
	}
	return nil
}
