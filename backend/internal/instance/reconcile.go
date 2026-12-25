package instance

import (
	"context"
	"database/sql"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const nudgeInterval = 15 * time.Second

// change 收集事务中的变化，提交后再发布事件。
type change struct {
	instances map[string]bool
	revisions []revisionChange
}

type revisionChange struct {
	id     string
	rev    int64
	status string
}

// update 在写事务中执行 fn，成功后发布事件并唤醒下发。
func (m *Module) update(ctx context.Context, fn func(tx *sql.Tx, c *change) error) error {
	c := change{instances: map[string]bool{}}
	if err := m.DB.Tx(ctx, func(tx *sql.Tx) error { return fn(tx, &c) }); err != nil {
		return err
	}
	for _, r := range c.revisions {
		m.publishRevision(r.id, r.rev, r.status)
	}
	for id := range c.instances {
		m.Bus.Publish(events.InstanceChanged, id, nil)
	}
	if len(c.instances)+len(c.revisions) > 0 {
		m.poke() // 可能有实例在等待它
	}
	return nil
}

func (m *Module) setRevision(ctx context.Context, tx store.Querier, c *change, r row, status string, code protocol.ErrorCode, msg string) error {
	ok, err := setRevision(ctx, tx, r.ID, r.last.Revision, status, code, msg)
	if ok {
		c.revisions = append(c.revisions, revisionChange{r.ID, r.last.Revision, status})
	}
	return err
}

func (m *Module) onConnect(ctx context.Context, nodeID string, h protocol.Hello) error {
	m.mu.Lock()
	m.connected[nodeID] = time.Now()
	m.mu.Unlock()
	defer m.poke()
	return m.reconcile(ctx, nodeID, h.Instances, true, true)
}

func (m *Module) onStatus(ctx context.Context, nodeID string, e protocol.Envelope) error {
	s, err := protocol.Decode[protocol.InstanceStatus](e)
	if err != nil {
		return err
	}
	return m.reconcile(ctx, nodeID, s.Instances, s.Full, false)
}

// reconcile 用 agent 上报的实际状态更新数据库，并纠正不一致。规则见 docs/agent-protocol.md 的“对账”。
func (m *Module) reconcile(ctx context.Context, nodeID string, reports []protocol.InstanceReport, full, hello bool) error {
	return m.update(ctx, func(tx *sql.Tx, c *change) error {
		rows, err := queryRows(ctx, tx, "WHERE i.node_id = ?", nodeID)
		if err != nil {
			return err
		}
		known := make(map[string]row, len(rows))
		for _, r := range rows {
			known[r.ID] = r
		}
		for _, rep := range reports {
			r, ok := known[rep.InstanceID]
			delete(known, rep.InstanceID)
			switch {
			case !ok:
				if !hello { // 刚删除的实例可能仍出现在在途的上报中，只在握手时处理
					continue
				}
				err = m.removeUnknown(ctx, tx, nodeID, rep.InstanceID)
			case r.Deleting:
				if hello {
					err = m.resendRemove(ctx, tx, r)
				}
			default:
				err = m.report(ctx, tx, c, r, rep)
			}
			if err != nil {
				return err
			}
		}
		if !full {
			return nil
		}
		for _, r := range known {
			if err := m.missing(ctx, tx, c, r); err != nil {
				return err
			}
		}
		return nil
	})
}

// removeUnknown 清理面板中不存在的实例，例如恢复备份之后。
func (m *Module) removeUnknown(ctx context.Context, tx store.Querier, nodeID, instanceID string) error {
	m.Log.Warn("节点上有面板不认识的实例，将移除", "node", nodeID, "instance", instanceID)
	if _, err := m.Gateway.Enqueue(ctx, tx, nodeID, protocol.TypeInstanceRemove, protocol.InstanceRemove{InstanceID: instanceID}); err != nil {
		return err
	}
	return m.Audit.Record(ctx, tx, auth.AuditEntry{Actor: "system", Action: "instance.remove_unknown",
		TargetType: "instance", TargetID: instanceID, Detail: map[string]any{"node_id": nodeID}})
}

func (m *Module) resendRemove(ctx context.Context, tx store.Querier, r row) error {
	cmd, err := m.Gateway.Enqueue(ctx, tx, r.NodeID, protocol.TypeInstanceRemove, protocol.InstanceRemove{InstanceID: r.ID})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE instances SET remove_command_id = ? WHERE id = ?`, cmd, r.ID)
	return err
}

// missing 处理 agent 上没有的实例。
func (m *Module) missing(ctx context.Context, tx store.Querier, c *change, r row) error {
	if r.Deleting {
		c.instances[r.ID] = true
		return deleteRow(ctx, tx, r.ID)
	}
	if r.AppliedRevision == 0 || r.last.open() {
		return nil
	}
	c.instances[r.ID] = true
	if _, err := tx.ExecContext(ctx, `UPDATE instances SET applied_revision = 0, actual_state = 'unknown', actual_version = '' WHERE id = ?`, r.ID); err != nil {
		return err
	}
	return m.RequestDeploy(ctx, tx, r.ID, "instance.reconcile")
}

// report 处理单个实例的上报。
func (m *Module) report(ctx context.Context, tx store.Querier, c *change, r row, rep protocol.InstanceReport) error {
	applied := r.AppliedRevision
	if rep.AppliedRevision != applied {
		var digest string
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(content_sha256), '') FROM config_revisions WHERE instance_id = ? AND revision = ?`,
			r.ID, rep.AppliedRevision).Scan(&digest)
		if err != nil {
			return err
		}
		applied = 0 // 不认识的修订（例如恢复备份后）按未生效处理
		if digest != "" && digest == rep.AppliedDigest {
			applied = rep.AppliedRevision
		}
	}
	if r.last.open() {
		var err error
		switch {
		case applied == r.last.Revision:
			err = m.setRevision(ctx, tx, c, r, revApplied, "", "")
		case rep.HighestRevision > r.last.Revision:
			err = m.setRevision(ctx, tx, c, r, revSuperseded, "", "")
		case rep.HighestRevision == r.last.Revision:
			err = m.setRevision(ctx, tx, c, r, revApplying, "", "") // 已接收，等待结果
		}
		if err != nil {
			return err
		}
	}
	latest := max(r.LatestRevision, rep.HighestRevision)
	_, err := tx.ExecContext(ctx, `UPDATE instances SET actual_state = ?, actual_version = ?, last_error = ?, applied_revision = ?, latest_revision = ?, status_at = ?
		WHERE id = ?`, rep.State, rep.FRPVersion, rep.LastError, applied, latest, store.Millis(time.Now()), r.ID)
	if err != nil {
		return err
	}
	if r.ActualState != string(rep.State) || r.ActualVersion != rep.FRPVersion || r.LastError != rep.LastError ||
		r.AppliedRevision != applied || r.LatestRevision != latest {
		c.instances[r.ID] = true
	}
	if latest != r.LatestRevision {
		// 面板的修订号偏小（恢复了旧备份），从 agent 见过的最大值之后重新生成。
		if err := m.RequestDeploy(ctx, tx, r.ID, "instance.reconcile"); err != nil {
			return err
		}
	}
	return m.alignDesired(ctx, tx, r, rep)
}

// alignDesired 在期望状态不一致时补发启停命令。上报可能早于在途命令，因此限制频率；重复启停没有副作用。
func (m *Module) alignDesired(ctx context.Context, tx store.Querier, r row, rep protocol.InstanceReport) error {
	if rep.AppliedRevision == 0 || rep.DesiredState == r.DesiredState || r.last.open() {
		return nil
	}
	m.mu.Lock()
	recent := time.Since(m.nudged[r.ID]) < nudgeInterval
	if !recent {
		m.nudged[r.ID] = time.Now()
	}
	m.mu.Unlock()
	if recent {
		return nil
	}
	return m.sendDesired(ctx, tx, r.NodeID, r.ID, r.DesiredState)
}

func (m *Module) sendDesired(ctx context.Context, q store.Querier, nodeID, instanceID string, desired protocol.DesiredState) error {
	action := protocol.ActionStart
	if desired == protocol.DesiredStopped {
		action = protocol.ActionStop
	}
	_, err := m.Gateway.Enqueue(ctx, q, nodeID, protocol.TypeInstanceControl, protocol.InstanceControl{InstanceID: instanceID, Action: action})
	return err
}

func (m *Module) byCommand(ctx context.Context, q store.Querier, nodeID, commandID string) (row, bool, error) {
	if commandID == "" {
		return row{}, false, nil
	}
	rows, err := queryRows(ctx, q, "WHERE i.node_id = ? AND (r.command_id = ? OR i.remove_command_id = ?)", nodeID, commandID, commandID)
	if err != nil || len(rows) == 0 {
		return row{}, false, err
	}
	return rows[0], true, nil
}

func (m *Module) onProgress(ctx context.Context, nodeID string, e protocol.Envelope) error {
	return m.update(ctx, func(tx *sql.Tx, c *change) error {
		r, ok, err := m.byCommand(ctx, tx, nodeID, e.ReplyTo)
		if err != nil || !ok || r.last.CommandID != e.ReplyTo {
			return err
		}
		return m.setRevision(ctx, tx, c, r, revApplying, "", "")
	})
}

// onResult 处理命令的最终结果。结果可能重复到达，每一步都可重复执行。
func (m *Module) onResult(ctx context.Context, nodeID string, e protocol.Envelope) error {
	return m.update(ctx, func(tx *sql.Tx, c *change) error {
		r, ok, err := m.byCommand(ctx, tx, nodeID, e.ReplyTo)
		if err != nil {
			return err
		}
		switch {
		case ok && r.Deleting && r.removeCmd == e.ReplyTo:
			c.instances[r.ID] = true
			if e.Error == nil {
				return deleteRow(ctx, tx, r.ID)
			}
			_, err := tx.ExecContext(ctx, `UPDATE instances SET last_error = ? WHERE id = ?`, "移除失败："+e.Error.Message, r.ID)
			return err
		case ok && r.last.CommandID == e.ReplyTo:
			return m.applyResult(ctx, tx, c, r, e)
		}
		return m.controlResult(ctx, tx, c, nodeID, e)
	})
}

func (m *Module) applyResult(ctx context.Context, tx store.Querier, c *change, r row, e protocol.Envelope) error {
	res, decodeErr := protocol.Decode[protocol.ApplyResult](e)
	hasReport := decodeErr == nil && res.Report.InstanceID == r.ID
	var err error
	switch {
	case e.Error == nil:
		err = m.setRevision(ctx, tx, c, r, revApplied, "", "")
		if err == nil {
			_, err = tx.ExecContext(ctx, `UPDATE instances SET applied_revision = ? WHERE id = ?`, r.last.Revision, r.ID)
			r.AppliedRevision = r.last.Revision
		}
	case e.Error.Code == protocol.ErrStaleRevision:
		if r.last.open() {
			err = m.supersede(ctx, tx, r)
			c.instances[r.ID] = true
		}
	case e.Error.Code == protocol.ErrRolledBack:
		err = m.setRevision(ctx, tx, c, r, revRolledBack, e.Error.Code, e.Error.Message)
	default:
		err = m.setRevision(ctx, tx, c, r, revFailed, e.Error.Code, e.Error.Message)
	}
	if err != nil || !hasReport {
		return err
	}
	if r, err = getRow(ctx, tx, r.ID); err != nil {
		return err
	}
	return m.report(ctx, tx, c, r, res.Report)
}

func (m *Module) controlResult(ctx context.Context, tx store.Querier, c *change, nodeID string, e protocol.Envelope) error {
	rep, err := protocol.Decode[protocol.InstanceReport](e)
	if err != nil || rep.InstanceID == "" || rep.Kind == "" {
		return nil // 不是实例命令的结果
	}
	r, err := getRow(ctx, tx, rep.InstanceID)
	if err != nil || r.NodeID != nodeID || r.Deleting {
		if err == errNotFound {
			return nil
		}
		return err
	}
	if e.Error != nil && rep.LastError == "" {
		rep.LastError = e.Error.Message
	}
	return m.report(ctx, tx, c, r, rep)
}
