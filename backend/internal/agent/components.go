package agent

import (
	"context"
	"log/slog"

	"github.com/dingding229/ZFrp/backend/internal/agent/link"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/agent/state"
	"github.com/dingding229/ZFrp/backend/internal/agent/supervisor"
)

// Component 是 agent 的一项功能，例如 frp 进程管理、日志、流量采集。
type Component interface {
	// Register 在连接面板之前调用，登记命令处理函数、能力与状态来源。
	Register(l *link.Link)
	// Run 运行到 ctx 取消。不等待面板连接；返回前应停止自己启动的进程。
	Run(ctx context.Context) error
}

// newComponents 列出全部功能，新增功能只需在这里加一行。
func newComponents(dir state.Dir, log *slog.Logger) ([]Component, error) {
	c := &frpComponent{log: log.With("module", "supervisor"), changed: make(chan struct{}, 1)}
	s, err := supervisor.New(supervisor.Options{Dir: dir.Path(), Log: c.log,
		Emit: func(e protocol.Event) { c.link.Emit(e) },
		Changed: func() {
			select {
			case c.changed <- struct{}{}:
			default:
			}
		},
	})
	if err != nil {
		return nil, err
	}
	c.supervisor = s
	return []Component{c, newTrafficComponent(dir, s, log.With("module", "collector"))}, nil
}

type frpComponent struct {
	supervisor *supervisor.Supervisor
	link       *link.Link
	log        *slog.Logger
	changed    chan struct{}
}

func (c *frpComponent) Register(l *link.Link) {
	c.link = l
	l.Capability(string(protocol.KindFRPS), string(protocol.KindFRPC))
	l.Reports(c.supervisor.Reports)
	for _, typ := range []protocol.Type{protocol.TypeInstanceApply, protocol.TypeInstanceControl, protocol.TypeInstanceRemove} {
		l.Handle(typ, func(ctx context.Context, cmd protocol.Envelope, progress func(string)) (any, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-c.supervisor.Started():
			}
			res, err := c.supervisor.Execute(ctx, cmd.ID, cmd.Type, cmd.Payload, progress)
			if err != nil {
				return res, err
			}
			return res, nil
		})
	}
}

func (c *frpComponent) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-c.changed:
				// 不在看护的操作锁内等待网络。重连后的 hello 与定期全量上报会补齐状态。
				if err := c.link.Send(protocol.TypeInstanceStatus, protocol.InstanceStatus{Instances: c.supervisor.Reports()}); err != nil {
					c.log.Debug("上报实例状态失败", "error", err)
				}
			}
		}
	}()
	err := c.supervisor.Run(ctx)
	cancel()
	<-done
	return err
}
