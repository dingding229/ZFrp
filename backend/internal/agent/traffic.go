package agent

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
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
				Address: strings.TrimPrefix(a.URL, "http://"), User: a.User, Password: a.Password, Location: a.Location})
		}
	}
	return targets, nil
}

type trafficAck struct {
	session link.TrafficSession
	id      string
}

type trafficComponent struct {
	collector   *collector.Collector
	log         *slog.Logger
	link        *link.Link
	acks        chan trafficAck
	supervisor  *supervisor.Supervisor
	disabled    chan struct{}
	warnMu      sync.Mutex
	lastWarn    time.Time
}

func newTrafficComponent(dir state.Dir, s *supervisor.Supervisor, log *slog.Logger) *trafficComponent {
	c := &trafficComponent{log: log, acks: make(chan trafficAck, 128), disabled: make(chan struct{}, 1), supervisor: s}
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
		if where == "sample" || where == "send" {
			c.reportDisabled()
		}
	}
}

func (c *trafficComponent) Register(l *link.Link) {
	c.link = l
	if c.collector == nil {
		return
	}
	c.collector.EmitWarning = l.PersistEvent
	l.PrepareHello(func(base []protocol.InstanceReport) (reports []protocol.InstanceReport, err error) {
		defer func() {
			if p := recover(); p != nil {
				// Link logs the error and sends the unmodified base reports.
				reports, err = nil, fmt.Errorf("流量握手异常: %v", p)
			}
		}()
		if err := c.collector.Queue.PruneRemoved(c.supervisor.InstanceRemoved); err != nil {
			c.warnQueue(err)
		}
		reports, _, err = c.collector.Queue.PrepareHello(base)
		if err != nil {
			c.warnQueue(err)
		}
		// Return the partial result: one refused stream must not prevent
		// healthy instances from announcing their existing streams.
		return reports, nil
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
	var running sync.WaitGroup
	if c.collector == nil {
		c.reportDisabled()
	} else {
		running.Go(func() { c.runCollection(ctx) })
	}
	defer running.Wait()
	select {
	case <-ctx.Done():
		return nil
	case <-c.disabled:
		c.persistDisabled(ctx, c.link.PersistEvent, time.Minute)
	}
	// A durable event was queued. Ignore repeat notices for this agent run.
	<-ctx.Done()
	return nil
}

func (c *trafficComponent) runCollection(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer c.recover("sample")
		if err := c.collector.Run(ctx); err != nil && ctx.Err() == nil {
			c.log.Error("流量采集停止", "error", err)
			c.reportDisabled()
		}
	}()
	defer func() { cancel(); <-done }()
	defer c.recover("send")
	c.sendTraffic(ctx)
}

func (c *trafficComponent) sendTraffic(ctx context.Context) {
	q := c.collector.Queue
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var session link.TrafficSession
	var bound map[string]string
	var lastPrune time.Time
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
				c.warnQueue(err)
			} else {
				delete(sent, ack.id)
			}
		case now := <-ticker.C:
			if now.Sub(lastPrune) >= collector.DefaultInterval {
				lastPrune = now
				if err := q.PruneRemoved(c.supervisor.InstanceRemoved); err != nil {
					c.warnQueue(err)
				}
			}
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
				c.warnQueue(err)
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

func (c *trafficComponent) reportDisabled() {
	select {
	case c.disabled <- struct{}{}:
	default:
	}
}

func (c *trafficComponent) persistDisabled(ctx context.Context, persist func(protocol.Event) error, retry time.Duration) {
	e := protocol.Event{Level: protocol.LevelWarning, Type: "stats.collection_disabled", Message: "此设备的流量采集已停用；请检查设备日志", OccurredAt: time.Now().UTC()}
	for ctx.Err() == nil {
		err := persist(e)
		if err == nil {
			return
		}
		c.log.Warn("保存流量停用事件失败，将重试", "error", err)
		wait := time.NewTimer(retry)
		select {
		case <-ctx.Done():
			wait.Stop()
			return
		case <-wait.C:
		}
	}
}

func (c *trafficComponent) warnQueue(err error) {
	if c.collector.Queue.Blocked() {
		c.reportDisabled()
	}
	c.warnMu.Lock()
	defer c.warnMu.Unlock()
	now := time.Now()
	if now.Sub(c.lastWarn) >= time.Minute {
		c.lastWarn = now
		c.log.Warn("无法处理流量队列", "error", err)
	}
}
