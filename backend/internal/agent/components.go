package agent

import (
	"context"
	"log/slog"

	"github.com/dingding229/ZFrp/backend/internal/agent/link"
	"github.com/dingding229/ZFrp/backend/internal/agent/state"
)

// Component 是 agent 的一项功能，例如 frp 进程管理、日志、流量采集。
type Component interface {
	// Register 在连接面板之前调用，登记命令处理函数、能力与状态来源。
	Register(l *link.Link)
	// Run 运行到 ctx 取消。不等待面板连接；返回前应停止自己启动的进程。
	Run(ctx context.Context) error
}

// newComponents 列出全部功能，新增功能只需在这里加一行。
func newComponents(_ state.Dir, _ *slog.Logger) ([]Component, error) {
	return nil, nil
}
