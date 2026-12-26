package stats

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

func (m *Module) withConnection(ctx context.Context, nodeID string, fn func() error) error {
	if m.Connections == nil {
		return apierr.NotImplemented("stats.connection_gate")
	}
	return m.Connections.WithCurrentConnection(ctx, nodeID, fn)
}

func (m *Module) ownsServer(ctx context.Context, q store.Querier, nodeID, frpsID string) (bool, error) {
	if m.Servers == nil {
		return false, apierr.NotImplemented("stats.frps_owner")
	}
	server, err := m.Servers.Get(ctx, q, frpsID)
	if err != nil {
		if apierr.From(err).Status == http.StatusNotFound {
			return false, nil
		}
		return false, err
	}
	return server.NodeID == nodeID, nil
}

func (m *Module) handleConnect(ctx context.Context, nodeID string, h protocol.Hello) error {
	reports := make([]protocol.InstanceReport, 0)
	seen := map[string]string{}
	for _, r := range h.Instances {
		if r.Kind != protocol.KindFRPS || r.StreamID == "" {
			continue
		}
		if !validID(r.InstanceID) || !validID(r.StreamID) {
			return apierr.BadRequest("无效的 frps 流标识")
		}
		if other, exists := seen[r.InstanceID]; exists {
			if other != r.StreamID {
				return apierr.BadRequest("同一 frps 上报了多个流")
			}
			continue
		}
		seen[r.InstanceID] = r.StreamID
		reports = append(reports, protocol.InstanceReport{InstanceID: r.InstanceID, StreamID: r.StreamID})
	}
	if err := m.readiness(); err != nil {
		if len(reports) > 0 {
			m.warnStream(ctx, nodeID, "", "stats.unavailable", "流量统计未接线，跳过流量握手")
		}
		return nil
	}
	conn, known := node.ConnectionFromContext(ctx)
	if known {
		m.clearPending(conn, nil)
	}
	err := m.withConnection(ctx, nodeID, func() error {
		if len(reports) == 0 {
			return nil
		}
		return m.reconcileStreams(ctx, nodeID, reports)
	})
	if err != nil {
		if known && len(reports) > 0 {
			// The callback can expire before the connection does. A retry
			// must use its own context and pass the connection gate again.
			m.rememberHello(conn, reports)
		}
		m.warnStreamCause(ctx, nodeID, "", "stats.hello_failed", "流量握手未完成；新流样本将触发重试", err)
	}
	return err
}

type pendingHello struct {
	reports []protocol.InstanceReport
	stop    chan struct{}
}

func (m *Module) rememberHello(conn node.Connection, reports []protocol.InstanceReport) {
	m.pendingMu.Lock()
	defer m.pendingMu.Unlock()
	select {
	case <-conn.Done():
		return
	default:
	}
	if m.pending == nil {
		m.pending = make(map[node.Connection]*pendingHello)
	}
	if old := m.pending[conn]; old != nil {
		close(old.stop)
	} else if len(m.pending) >= 1024 {
		return // fail closed: unknown streams will not be ACKed
	}
	p := &pendingHello{reports: reports, stop: make(chan struct{})}
	m.pending[conn] = p
	go func() {
		select {
		case <-conn.Done():
			m.clearPending(conn, p)
		case <-p.stop:
		}
	}()
}

func (m *Module) clearPending(conn node.Connection, expected *pendingHello) {
	m.pendingMu.Lock()
	defer m.pendingMu.Unlock()
	if p := m.pending[conn]; p != nil && (expected == nil || p == expected) {
		delete(m.pending, conn)
		close(p.stop)
	}
}

// Caller must hold the connection gate for the received batch.
func (m *Module) retryHello(ctx context.Context, nodeID, frpsID, streamID string) error {
	conn, ok := node.ConnectionFromContext(ctx)
	if !ok {
		return nil
	}
	m.pendingMu.Lock()
	p := m.pending[conn]
	m.pendingMu.Unlock()
	if p == nil {
		return nil
	}
	for _, report := range p.reports {
		if report.InstanceID == frpsID && report.StreamID == streamID {
			// Retry the registered hello, never use a batch as authority to switch.
			if err := m.reconcileStreams(ctx, nodeID, p.reports); err != nil {
				return err
			}
			m.clearPending(conn, p)
			break
		}
	}
	return nil
}

func (m *Module) reconcileStreams(ctx context.Context, nodeID string, reports []protocol.InstanceReport) error {
	var retired []string
	now := time.Now()
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		for _, r := range reports {
			owned, err := m.ownsServer(ctx, tx, nodeID, r.InstanceID)
			if err != nil {
				return err
			}
			if !owned {
				continue
			} // unknown/orphan or another node's frps
			var retiredAt sql.NullInt64
			err = tx.QueryRowContext(ctx, `SELECT retired_at FROM traffic_streams WHERE frps_id=? AND stream_id=?`, r.InstanceID, r.StreamID).Scan(&retiredAt)
			switch {
			case err == nil:
				if retiredAt.Valid {
					retired = append(retired, r.InstanceID)
				}
				// Reconnecting with the current stream preserves last_sequence.
			case errors.Is(err, sql.ErrNoRows):
				if _, err := tx.ExecContext(ctx, `UPDATE traffic_streams SET retired_at=?,updated_at=? WHERE frps_id=? AND retired_at IS NULL`, store.Millis(now), store.Millis(now), r.InstanceID); err != nil {
					return err
				}
				if err := insertStream(ctx, tx, r.InstanceID, r.StreamID, now); err != nil {
					return err
				}
			default:
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, frpsID := range retired {
		m.warnStream(ctx, nodeID, frpsID, "stats.retired_stream", "设备上报了已退役的流，请删除该设备的 streams.json 并重启 agent")
	}
	return nil
}

func insertStream(ctx context.Context, q store.Querier, frpsID, streamID string, now time.Time) error {
	_, err := q.ExecContext(ctx, `INSERT INTO traffic_streams(frps_id,stream_id,last_sequence,updated_at) VALUES (?,?,0,?)`, frpsID, streamID, store.Millis(now))
	return err
}

const warningInterval = 5 * time.Minute
const maxWarningKeys = 1024

// Limit by authenticated node and reason (not agent-controlled stream IDs).
func (m *Module) warnStream(ctx context.Context, nodeID, frpsID, kind, message string) {
	m.warnStreamCause(ctx, nodeID, frpsID, kind, message, nil)
}

func (m *Module) warnStreamCause(ctx context.Context, nodeID, frpsID, kind, message string, cause error) {
	now := time.Now()
	m.warningMu.Lock()
	if m.warningAt == nil {
		m.warningAt = make(map[[2]string]time.Time)
	}
	k := [2]string{nodeID, kind}
	if last, ok := m.warningAt[k]; ok && now.Sub(last) < warningInterval {
		m.warningMu.Unlock()
		return
	}
	if len(m.warningAt) >= maxWarningKeys {
		for key, t := range m.warningAt {
			if now.Sub(t) >= warningInterval {
				delete(m.warningAt, key)
			}
		}
		if len(m.warningAt) >= maxWarningKeys {
			m.warningMu.Unlock()
			return
		}
	}
	m.warningAt[k] = now
	m.warningMu.Unlock()
	m.writeStreamWarning(ctx, nodeID, frpsID, kind, message, cause, now)
}

func (m *Module) warnUnownedBatch(ctx context.Context, nodeID, frpsID string) {
	const kind, message = "stats.unowned_batch", "已丢弃不存在或不属于该节点的 frps 样本"
	conn, ok := node.ConnectionFromContext(ctx)
	if !ok {
		m.warnStream(ctx, nodeID, frpsID, kind, message)
		return
	}
	m.warningMu.Lock()
	seen := m.unownedSeen[conn]
	if seen == nil {
		if m.unownedSeen == nil {
			m.unownedSeen = make(map[node.Connection]map[string]struct{})
		}
		seen = make(map[string]struct{})
		m.unownedSeen[conn] = seen
		go func() {
			<-conn.Done()
			m.warningMu.Lock()
			delete(m.unownedSeen, conn)
			m.warningMu.Unlock()
		}()
	}
	// Bound memory even if a peer keeps sending fabricated instance IDs.
	if _, exists := seen[frpsID]; exists || len(seen) >= maxWarningKeys {
		m.warningMu.Unlock()
		return
	}
	seen[frpsID] = struct{}{}
	m.warningMu.Unlock()
	m.writeStreamWarning(ctx, nodeID, frpsID, kind, message, nil, time.Now())
}

func (m *Module) writeStreamWarning(ctx context.Context, nodeID, frpsID, kind, message string, cause error, now time.Time) {
	if m.Log != nil {
		level := slog.LevelWarn
		if kind == "stats.unavailable" {
			level = slog.LevelError
		}
		args := []any{"node_id", nodeID, "frps_id", frpsID, "event_type", kind}
		if cause != nil {
			args = append(args, "error", cause)
		}
		m.Log.Log(ctx, level, message, args...)
	}
	if m.Warnings != nil {
		err := m.Warnings.RecordEvent(ctx, nodeID, protocol.Event{InstanceID: frpsID, Level: protocol.LevelWarning, Type: kind, Message: message, OccurredAt: now.UTC()})
		if err != nil && m.Log != nil {
			m.Log.Warn("保存流量告警事件失败", "error", err)
		}
	}
}
