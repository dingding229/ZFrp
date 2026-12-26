package agent

import (
	"context"
	"errors"
	"log/slog"
	"time"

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
	registerLogs(l, c.supervisor)
	types := []protocol.Type{protocol.TypeInstanceApply, protocol.TypeInstanceControl, protocol.TypeInstanceRemove}
	if c.supervisor.SupportsUpgrade() {
		l.Capability(protocol.CapUpgrade)
		types = append(types, protocol.TypeInstanceUpgrade)
	}
	for _, typ := range types {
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
		c.reportChanges(ctx, func() error {
			return c.link.Send(protocol.TypeInstanceStatus, protocol.InstanceStatus{Instances: c.supervisor.Reports()})
		})
	}()
	err := c.supervisor.Run(ctx)
	cancel()
	<-done
	return err
}

const (
	reportRetry    = 200 * time.Millisecond
	maxReportRetry = 5 * time.Second
)

func (c *frpComponent) reportChanges(ctx context.Context, send func() error) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.changed:
		}
		// hello 已取快照但尚未收到 welcome 时，Send 会返回 ErrOffline。
		// 保留这次待发送的变化；每次重试取最新快照，离线期间不积累旧状态。
		delay := reportRetry
		for ctx.Err() == nil {
			err := send()
			if err == nil {
				break
			}
			if !errors.Is(err, link.ErrOffline) && ctx.Err() == nil {
				c.log.Debug("上报实例状态失败，将重试", "error", err)
			}
			next := time.Now().Add(delay)
			timer := time.NewTimer(time.Until(next))
		wait:
			for {
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-c.changed:
					// 合并新变化。重置退避，但不能把已安排的重试往后推。
					delay = reportRetry
					if soon := time.Now().Add(reportRetry); soon.Before(next) {
						next = soon
						timer.Reset(time.Until(next))
					}
				case <-timer.C:
					break wait
				}
			}
			delay = min(delay*2, maxReportRetry)
		}
	}
}
