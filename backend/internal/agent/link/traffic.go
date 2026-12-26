package link

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

var errReconnect = errors.New("流量采集请求重新握手")

const reconnectInterval = 30 * time.Second

// PrepareHello registers the collector's report preparation, called before each
// hello, but not for periodic status. On error hello still sends the base reports.
func (l *Link) PrepareHello(f func([]protocol.InstanceReport) ([]protocol.InstanceReport, error)) {
	l.hello = f
}

func (l *Link) helloReports() []protocol.InstanceReport {
	base := l.instanceReports()
	if l.hello == nil {
		return base
	}
	reports, err := l.hello(slices.Clone(base))
	if err != nil {
		l.log.Error("准备流量握手失败", "error", err)
		return base
	}
	return slices.Clone(reports)
}

// TrafficSession is a comparable handle for one welcomed connection, not a
// reference to whichever connection happens to be current when it is used.
type TrafficSession struct{ s *session }

// TrafficSession snapshots the current welcomed connection, if there is one.
func (l *Link) TrafficSession() (TrafficSession, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sess == nil || l.sess.ctx.Err() != nil {
		return TrafficSession{}, false
	}
	return TrafficSession{l.sess}, true
}

// Done closes when this session ends. AnnouncedStreams is safe to use after Done.
func (c TrafficSession) Done() <-chan struct{} { return c.s.ctx.Done() }

// AnnouncedStreams returns a copy of the frps bindings actually sent in hello.
func (c TrafficSession) AnnouncedStreams() map[string]string { return maps.Clone(c.s.streams) }

// SendBatch sends the collector's existing stats.batch envelope (including its
// original ID). It never migrates to another connection and does not queue or retry.
func (c TrafficSession) SendBatch(ctx context.Context, batch protocol.Envelope) error {
	if c.s == nil || c.s.ctx.Err() != nil {
		return ErrOffline
	}
	if batch.Type != protocol.TypeStatsBatch || batch.ID == "" || batch.ReplyTo != "" {
		return errors.New("需要带原消息 ID 的 stats.batch")
	}
	_, err := c.s.writeContext(ctx, batch)
	if err != nil && c.s.ctx.Err() != nil {
		return ErrOffline
	}
	return err
}

// OnAck registers the receiver for ACKs not consumed by credential rotation or
// the event outbox. ACKs carry no message type; ignore unknown or duplicate IDs.
// The callback runs in the read loop and must return promptly without waiting for
// additional frames; the queue owns persistence and retry policy.
func (l *Link) OnAck(f func(TrafficSession, string)) { l.onAck = f }

// RequestReconnect requests a fresh hello for this session only. Requests are
// coalesced across sessions for 30 seconds and still use Run's normal backoff.
// It returns false if the session is stale or another request was accepted recently.
func (c TrafficSession) RequestReconnect() bool {
	if c.s == nil {
		return false
	}
	l := c.s.l
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.sess != c.s || c.s.ctx.Err() != nil || now.Sub(l.lastReconnect) < reconnectInterval {
		return false
	}
	l.lastReconnect = now
	c.s.cancel(errReconnect)
	return true
}
