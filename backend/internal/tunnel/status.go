package tunnel

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

func (m *Module) effectiveStatus(t tunnelRow, nodeID string) string {
	if t.Enabled && m.Gateway != nil && !m.Gateway.Online(nodeID) {
		return "offline"
	}
	return t.Status
}
func (m *Module) handleStatus(ctx context.Context, nodeID string, e protocol.Envelope) error {
	s, err := protocol.Decode[protocol.InstanceStatus](e)
	if err != nil {
		return err
	}
	return m.applyStatus(ctx, nodeID, s, e.SentAt)
}
func (m *Module) onConnect(ctx context.Context, nodeID string, h protocol.Hello) error {
	return m.applyStatus(ctx, nodeID, protocol.InstanceStatus{Instances: h.Instances, Full: true}, time.Time{})
}
func reportedStatus(report protocol.InstanceReport, p *protocol.ProxyStatus) (string, string) {
	switch report.State {
	case protocol.StateStarting:
		return "waiting", ""
	case protocol.StateRunning:
		if p == nil {
			return "waiting", ""
		}
		// Never persist diagnostics containing raw frp or attacker-supplied strings.
		// Full redacted diagnostics are available from the logs module.
		if p.Error != "" || strings.Contains(strings.ToLower(p.Status), "error") {
			return "error", "frp 报告代理启动或运行错误，请查看实例日志"
		}
		if p.Status == "running" {
			return "running", ""
		}
		return "waiting", ""
	case protocol.StateFailed:
		return "offline", ""
	default:
		return "offline", ""
	}
}
func (m *Module) applyStatus(ctx context.Context, nodeID string, s protocol.InstanceStatus, at time.Time) error {
	reports := map[string]protocol.InstanceReport{}
	for _, r := range s.Instances {
		if r.Kind == protocol.KindFRPC {
			reports[r.InstanceID] = r
		}
	}
	if s.Full {
		clients, err := m.Clients.List(ctx)
		if err != nil {
			if apierr.From(err).Status == 501 {
				return nil
			}
			return err
		}
		for _, c := range clients {
			if c.NodeID == nodeID {
				if _, ok := reports[c.ID]; !ok {
					reports[c.ID] = protocol.InstanceReport{InstanceID: c.ID, State: protocol.StateStopped}
				}
			}
		}
	}
	changed := map[string]bool{}
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		for clientID, report := range reports {
			client, err := m.Clients.Get(ctx, tx, clientID)
			if err != nil {
				if status := apierr.From(err).Status; status == 404 || status == 501 {
					continue
				}
				return err
			}
			if client.NodeID != nodeID {
				continue
			}
			proxies := map[string]protocol.ProxyStatus{}
			for _, p := range report.Proxies {
				proxies[p.Name] = p
			}
			ts, err := readRows(ctx, tx, scanTunnel, tunnelSelect+` WHERE frpc_id=? AND enabled=1`, clientID)
			if err != nil {
				return err
			}
			for _, t := range ts {
				var proxy *protocol.ProxyStatus
				if p, ok := proxies[t.ID]; ok && p.Type == t.Type {
					proxy = &p
				}
				st, msg := reportedStatus(report, proxy)
				var stamp *int64
				if !at.IsZero() {
					ms := store.Millis(at)
					stamp = &ms
				}
				res, err := tx.ExecContext(ctx, `UPDATE tunnels SET runtime_status=?,runtime_error=?,runtime_at=? WHERE id=? AND (? IS NULL OR runtime_at IS NULL OR runtime_at<=?)`, st, msg, stamp, t.ID, stamp, stamp)
				if err != nil {
					return err
				}
				n, err := res.RowsAffected()
				if err != nil {
					return err
				}
				if n != 0 && (st != t.Status || msg != t.StatusError) {
					changed[t.ID] = true
				}
			}
		}
		return nil
	})
	if err == nil {
		m.publish(changed)
	}
	return err
}
