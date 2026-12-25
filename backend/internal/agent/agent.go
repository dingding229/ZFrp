// Package agent 是运行在 frps 服务器或 frpc 设备上的程序：连接面板，管理本机 frp 进程。
//
// 计划的子包（阶段 1 起实现）：
//
//	link        注册、凭证、WebSocket 连接与重连、消息去重
//	supervisor  frp 进程的启动、停止、健康检查与配置切换
//	frpbin      下载、校验与存放各版本 frp
//	frplog      日志读取与脱敏
//	collector   从 frps 本地接口采集流量
//	state       本地状态的原子读写
package agent

import (
	"context"
	"errors"
	"log/slog"

	"github.com/dingding229/ZFrp/backend/internal/config"
)

// ErrNotImplemented 让占位程序明确失败，而不是看起来在正常运行。
var ErrNotImplemented = errors.New("agent 尚未实现")

// Run 运行 agent 直到 ctx 取消。
func Run(_ context.Context, cfg config.Agent, log *slog.Logger) error {
	log.Info("agent 配置有效", "panel", cfg.PanelURL.Host, "state_dir", cfg.StateDir)
	return ErrNotImplemented
}
