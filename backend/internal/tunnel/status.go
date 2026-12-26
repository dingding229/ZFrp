package tunnel

import (
	"context"
	"database/sql"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/store"
	"strings"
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
	return m.applyStatus(ctx, nodeID, s)
}
func (m *Module) onConnect(ctx context.Context, nodeID string, h protocol.Hello) error {
	return m.applyStatus(ctx, nodeID, protocol.InstanceStatus{Instances: h.Instances, Full: true})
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
		reason := strings.ToLower(p.Status + " " + p.Error)
		switch {
		case strings.Contains(reason, "check failed"):
			return "error", "frp 代理健康检查失败"
		case strings.Contains(reason, "port already used"), strings.Contains(reason, "port unavailable"):
			return "error", "frps 不能分配远程端口：端口已占用或不可用"
		case strings.Contains(reason, "port not allowed"):
			return "error", "远程端口不在 frps 的允许范围内"
		case strings.Contains(reason, "router config conflict"):
			return "error", "frps 上已有冲突的域名路由"
		case p.Error != "" || strings.Contains(strings.ToLower(p.Status), "error"):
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

func matchingProxy(proxies map[string]protocol.ProxyStatus, t tunnelRow) *protocol.ProxyStatus {
	if p, ok := proxies[t.ID]; ok && p.Type == t.Type {
		return &p
	}
	return nil
}

// instanceSnapshot is O2's transactional read, including any pending deploy request.
// Keep it narrow so S2 may be compiled against the interfaces-only baseline.
type instanceSnapshot interface {
	Lookup(context.Context, store.Querier, string) (instance.Instance, error)
}

func (m *Module) lookupInstance(ctx context.Context, q store.Querier, id string) (instance.Instance, error) {
	source, ok := m.Instances.(instanceSnapshot)
	if !ok {
		return instance.Instance{}, apierr.NotImplemented("instance.lookup_in_transaction")
	}
	return source.Lookup(ctx, q, id)
}

type statusClients interface {
	StatusClientIDs(context.Context, store.Querier, string) ([]string, error)
}

func (m *Module) applyStatus(ctx context.Context, nodeID string, s protocol.InstanceStatus) error {
	reports := map[string]protocol.InstanceReport{}
	for _, r := range s.Instances {
		if r.Kind == protocol.KindFRPC {
			reports[r.InstanceID] = r
		}
	}
	clients, scoped := m.Clients.(statusClients)
	if s.Full && !scoped {
		return nil // The interfaces-only frpc implementation cannot list real instances.
	}
	changed := map[string]bool{}
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if s.Full {
			ids, err := clients.StatusClientIDs(ctx, tx, nodeID)
			if err != nil {
				if apierr.From(err).Status == 501 {
					return nil
				}
				return err
			}
			for _, id := range ids {
				if _, ok := reports[id]; !ok {
					reports[id] = protocol.InstanceReport{InstanceID: id, State: protocol.StateStopped}
				}
			}
		}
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
			// Gateway orders reports and reconciles the instance first. Use panel
			// time only for observation, not to compare agent reports.
			var current instance.Sync
			if report.State == protocol.StateRunning {
				inst, err := m.lookupInstance(ctx, tx, clientID)
				if err != nil {
					return err
				}
				current = inst.Sync
				if report.AppliedRevision < 0 || current.AppliedRevision != report.AppliedRevision {
					continue
				}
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
				st, msg := "waiting", ""
				if report.State == protocol.StateRunning && report.AppliedRevision <= t.RevisionFloor {
					// A queued edit can render the already-applied config (no new revision).
					// Once O2 confirms that, this proven revision remains usable even during
					// a later unrelated deployment failure on the same instance.
					confirmed := report.AppliedRevision > 0 && current.Status == "synced" && current.LatestRevision == report.AppliedRevision && t.RevisionFloor == report.AppliedRevision
					if confirmed {
						t.RevisionFloor = report.AppliedRevision - 1
					} else if t.Status != "offline" {
						continue
					}
					// A running instance with an unproven revision is no longer offline,
					// but its old proxy result must not say this tunnel is running or failed.
					if confirmed {
						st, msg = reportedStatus(report, matchingProxy(proxies, t))
					}
				} else {
					st, msg = reportedStatus(report, matchingProxy(proxies, t))
				}

				res, err := tx.ExecContext(ctx, `UPDATE tunnels SET runtime_status=?,runtime_error=?,runtime_at=?,runtime_revision_floor=? WHERE id=?`, st, msg, nowMillis(), t.RevisionFloor, t.ID)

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
