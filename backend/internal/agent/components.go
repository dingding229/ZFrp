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
//
// 流量采集也在此接入：Register 中用 link.Streams 提供流 ID，Run 中运行采集。任一组件返回错误都会停止整个 agent，
// 因此统计这类非核心功能打不开本地数据时，应记录日志并停用自己，而不是返回错误。
func newComponents(_ state.Dir, _ *slog.Logger) ([]Component, error) {
	return nil, nil
}
