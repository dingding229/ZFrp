package agent

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/collector"
	"github.com/dingding229/ZFrp/backend/internal/agent/link"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/agent/state"
	"github.com/dingding229/ZFrp/backend/internal/agent/supervisor"
)

type trafficSource struct{ s *supervisor.Supervisor }

func (s trafficSource) FrpsTargets(ctx context.Context) ([]collector.Target, error) {
	var targets []collector.Target
	for _, r := range s.s.Reports() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if r.Kind != protocol.KindFRPS {
			continue
		}
		if a, ok := s.s.Admin(r.InstanceID); ok {
			// Admin guarantees an HTTP URL with only a loopback address and port.
			targets = append(targets, collector.Target{InstanceID: r.InstanceID, Epoch: a.Epoch,
				Address: strings.TrimPrefix(a.URL, "http://"), User: a.User, Password: a.Password})
		}
	}
	return targets, nil
}

type trafficAck struct {
	session link.TrafficSession
	id      string
}

type trafficComponent struct {
	collector *collector.Collector
	log       *slog.Logger
	link      *link.Link
	acks      chan trafficAck
}

func newTrafficComponent(dir state.Dir, s *supervisor.Supervisor, log *slog.Logger) *trafficComponent {
	c := &trafficComponent{log: log, acks: make(chan trafficAck, 128)}
	q, err := collector.Open(dir.Path())
	if err != nil {
		log.Error("流量采集已停用：无法打开队列", "error", err)
		return c
	}
	c.collector = &collector.Collector{Queue: q, Log: log, Source: trafficSource{s}}
	return c
}

func (c *trafficComponent) recover(where string) {
	if p := recover(); p != nil {
		c.log.Error("流量采集发生异常", "where", where, "error", p)
	}
}

func (c *trafficComponent) Register(l *link.Link) {
	if c.collector == nil {
		return
	}
	c.link = l
	l.PrepareHello(func(base []protocol.InstanceReport) (reports []protocol.InstanceReport, err error) {
		defer func() {
			if p := recover(); p != nil {
				// Link logs the error and sends the unmodified base reports.
				reports, err = nil, fmt.Errorf("流量握手异常: %v", p)
			}
		}()
		reports, _, err = c.collector.Queue.PrepareHello(base)
		return
	})
	l.OnAck(func(session link.TrafficSession, id string) {
		defer c.recover("ack")
		select {
		case c.acks <- trafficAck{session, id}:
		default:
			// Don't block the link read loop on disk I/O. Dropped notices
			// leave batches pending; the panel can ACK the next retry.
		}
	})
}

func (c *trafficComponent) Run(ctx context.Context) error {
	if c.collector == nil {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer c.recover("sample")
		if err := c.collector.Run(ctx); err != nil && ctx.Err() == nil {
			c.log.Error("流量采集停止", "error", err)
		}
	}()
	defer func() { cancel(); <-done }()
	defer c.recover("send")
	c.sendTraffic(ctx)
	return nil
}

func (c *trafficComponent) sendTraffic(ctx context.Context) {
	q := c.collector.Queue
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var session link.TrafficSession
	var bound map[string]string
	sent := make(map[string]time.Time)
	for {
		select {
		case <-ctx.Done():
			return
		case ack := <-c.acks:
			if ack.session != session || sent[ack.id].IsZero() {
				continue
			}
			if err := q.Confirm(ack.id); err != nil {
				c.log.Warn("无法保存流量确认", "error", err)
			} else {
				delete(sent, ack.id)
			}
		case now := <-ticker.C:
			current, ok := c.link.TrafficSession()
			if !ok {
				continue
			}
			if current != session {
				session, bound = current, current.AnnouncedStreams()
				clear(sent)
			}
			if q.RequestReconnect(bound, now, session.RequestReconnect) {
				continue
			}
			batches, err := q.Ready(bound)
			if err != nil {
				c.log.Warn("无法读取待发送流量", "error", err)
				continue
			}
			stillPending := make(map[string]time.Time, len(batches))
			for _, b := range batches {
				last := sent[b.ID]
				if last.IsZero() || now.Sub(last) >= 10*time.Second {
					if err := session.SendBatch(ctx, b); err != nil {
						c.log.Debug("发送流量失败", "error", err)
					} else {
						last = time.Now()
					}
				}
				stillPending[b.ID] = last
			}
			sent = stillPending
		}
	}
}
