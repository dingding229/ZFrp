package instance

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const nudgeInterval = 15 * time.Second

// origin 是一次上报的来源，决定如何判断新旧。
type origin int

const (
	fromHello         origin = iota // 握手：agent 的当前状态，数据丢失后序号可能变小，以它为准
	fromStatus                      // 同一连接内的主动上报
	fromResult                      // 命令结果附带的状态，可能是很久以前保存的
	fromControlResult               // 新序号的启停结果可证明过期升级已结束
)

// change 收集事务中的变化，提交后再发布事件。
type change struct {
	instances       map[string]bool
	revisions       []revisionChange
	events          []nodeEvent
	committedEvents []node.Event
	stageID         string
	stage           applyStage
	removedID       string
}

type revisionChange struct {
	id     string
	rev    int64
	status string
}

type nodeEvent struct {
	nodeID string
	protocol.Event
}

// update 在写事务中执行 fn，成功后发布事件并唤醒下发。网关的处理函数只能经由它、用收到的 ctx 写库：
// 节点凭证失效时网关取消 ctx，旧连接的内容才不会落地。
func (m *Module) update(ctx context.Context, fn func(tx *sql.Tx, c *change) error) error {
	c := change{instances: map[string]bool{}}
	if err := m.DB.Tx(ctx, func(tx *sql.Tx) error { return fn(tx, &c) }); err != nil {
		return err
	}
	m.publishChanges(ctx, &c)
	return nil
}

func (m *Module) publishChanges(ctx context.Context, c *change) {
	if c.removedID != "" {
		m.forgetRemovedStage(c.removedID)
	}
	if c.stageID != "" && m.rememberStage(ctx, c.stageID, c.stage) && len(c.revisions) == 0 {
		m.Bus.Publish(events.InstanceChanged, c.stageID, nil)
	}
	for _, r := range c.revisions {
		m.publishRevision(r.id, r.rev, r.status)
	}
	for id := range c.instances {
		m.Bus.Publish(events.InstanceChanged, id, nil)
	}
	for _, e := range c.committedEvents {
		m.Bus.Publish(events.NodeEvent, e.NodeID, e)
	}
	for _, e := range c.events {
		m.recordEvent(ctx, e)
	}
	if len(c.instances)+len(c.revisions) > 0 {
		m.poke() // 可能有实例在等待它
	}
}

func (m *Module) recordEvent(ctx context.Context, e nodeEvent) {
	m.Log.Warn(e.Message, "node", e.nodeID, "instance", e.InstanceID)
	if r, ok := m.Gateway.(EventRecorder); ok {
		if err := r.RecordEvent(ctx, e.nodeID, e.Event); err != nil {
			m.Log.Error("记录事件失败", "error", err)
		}
	}
}

func (m *Module) setRevision(ctx context.Context, tx store.Querier, c *change, r row, status string, code protocol.ErrorCode, msg string) error {
	ok, err := setRevision(ctx, tx, r.ID, r.last.Revision, status, code, msg)
	if ok {
		c.revisions = append(c.revisions, revisionChange{r.ID, r.last.Revision, status})
	}
	return err
}

func (m *Module) onConnect(ctx context.Context, nodeID string, h protocol.Hello) error {
	defer m.poke()
	m.clearStagesOnConnect(nodeID)
	return m.reconcile(ctx, nodeID, h.Instances, true, fromHello)
}

func (m *Module) onStatus(ctx context.Context, nodeID string, e protocol.Envelope) error {
	s, err := protocol.Decode[protocol.InstanceStatus](e)
	if err != nil {
		return err
	}
	return m.reconcile(ctx, nodeID, s.Instances, s.Full, fromStatus)
}

// reconcile 用 agent 上报的实际状态更新数据库，并纠正不一致。规则见 docs/agent-protocol.md 的“对账”。
func (m *Module) reconcile(ctx context.Context, nodeID string, reports []protocol.InstanceReport, full bool, from origin) error {
	return m.update(ctx, func(tx *sql.Tx, c *change) error {
		rows, err := queryRows(ctx, tx, "WHERE i.node_id = ?", nodeID)
		if err != nil {
			return err
		}
		known := make(map[string]row, len(rows))
		for _, r := range rows {
			if from == fromHello {
				if err := m.replaceApplyOnReconnect(ctx, tx, c, &r); err != nil {
					return err
				}
			}
			known[r.ID] = r
		}
		for _, rep := range reports {
			r, ok := known[rep.InstanceID]
			delete(known, rep.InstanceID)
			switch {
			case !ok: // 刚删除的实例可能仍出现在在途的上报中，只在握手时登记新的
				err = m.orphan(ctx, tx, c, nodeID, rep, from == fromHello)
			case r.Deleting:
				if err = raiseSeq(ctx, tx, r.ID, rep.HighestSeq); err == nil && from == fromHello {
					err = m.ensureRemove(ctx, tx, r)
				}
			default:
				err = m.report(ctx, tx, c, r, rep, full, from)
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
		return forgetOrphans(ctx, tx, nodeID, reports)
	})
}

// replaceApplyOnReconnect keeps the latest explicit redeploy request, but stops
// replaying its superseded apply (which contains the old download URL). The
// gateway has not started sending commands for this connection yet. While a
// connection stays up, the old apply is still allowed to finish normally.
func (m *Module) replaceApplyOnReconnect(ctx context.Context, tx *sql.Tx, c *change, r *row) error {
	if r.Deleting || !r.requested || r.reason != reasonRedeploy || !r.last.open() || r.last.CommandID == "" {
		return nil
	}
	// A later restart, for example, must act on this apply, not on the
	// previously installed configuration or a new apply queued after it.
	if barrier, err := node.HasLaterApplyBarrier(ctx, tx, r.NodeID, r.ID, r.last.CommandID); err != nil || barrier {
		return err
	}
	const msg = "重连后按重新下发请求生成新修订"
	res, err := tx.ExecContext(ctx, `UPDATE node_commands SET status = 'expired', error_code = ?, error_message = ?, finished_at = ?
		WHERE id = ? AND node_id = ? AND type = ? AND status IN ('pending', 'sent')`,
		protocol.ErrSuperseded, msg, store.Millis(time.Now()), r.last.CommandID, r.NodeID, protocol.TypeInstanceApply)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if err := m.setRevision(ctx, tx, c, *r, revSuperseded, protocol.ErrSuperseded, msg); err != nil {
		return err
	}
	r.last.Status = revSuperseded
	return nil
}

// missing 处理 agent 上没有的实例。
func (m *Module) missing(ctx context.Context, tx store.Querier, c *change, r row) error {
	if r.Deleting { // 仍要得到移除命令的结果：agent 会留下墓碑，迟到的下发才不会让它复活
		return m.ensureRemove(ctx, tx, r)
	}
	if r.last.open() || (r.AppliedRevision == 0 && r.last.Status != revApplied) {
		return nil
	}
	c.instances[r.ID] = true
	if _, err := tx.ExecContext(ctx, `UPDATE instances SET applied_revision = 0, actual_state = 'unknown', actual_version = '', observed_seq = 0 WHERE id = ?`, r.ID); err != nil {
		return err
	}
	if r.requested { // 已在等待下发，保留原因说明
		return nil
	}
	return m.RequestDeploy(ctx, tx, r.ID, reasonReconcile)
}

// raise 把计数提高到 agent 见过的最大值。面板的修订号偏小（恢复了旧备份）时，从最大值之后重新生成。
// 与上报的新旧无关：最大值只增不减，旧的上报也有意义。
func (m *Module) raise(ctx context.Context, tx store.Querier, c *change, r *row, rep protocol.InstanceReport) error {
	if err := raiseSeq(ctx, tx, r.ID, rep.HighestSeq); err != nil || rep.HighestRevision <= r.LatestRevision {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE instances SET latest_revision = ? WHERE id = ?`, rep.HighestRevision, r.ID); err != nil {
		return err
	}
	r.LatestRevision = rep.HighestRevision
	c.instances[r.ID] = true
	if r.Deleting {
		return nil
	}
	r.requested = true
	return m.RequestDeploy(ctx, tx, r.ID, reasonReconcile)
}

// report 处理单个实例的上报。full 表示全量上报，此时还要纠正配置不一致。
//
// 上报只更新观察到的状态与计数，不结束修订：修订只凭命令结果结束，否则下一次下发会先于上一条命令的结果。
func (m *Module) report(ctx context.Context, tx store.Querier, c *change, r row, rep protocol.InstanceReport, full bool, from origin) error {
	if err := m.raise(ctx, tx, c, &r, rep); err != nil {
		return err
	}
	if r.outdated(rep, from) {
		return nil
	}
	if from != fromResult {
		if err := m.adoptLateUpgrade(ctx, tx, c, &r, rep); err != nil {
			return err
		}
	}
	var applied int64
	if rep.AppliedRevision > 0 {
		var recorded bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM config_revisions
   WHERE instance_id=? AND revision=? AND frp_version=? AND content_sha256=? AND content_sha256<>'')`,
			r.ID, rep.AppliedRevision, rep.FRPVersion, rep.AppliedDigest).Scan(&recorded)
		if err != nil {
			return err
		}
		if recorded {
			applied = rep.AppliedRevision
		}
	}
	if r.last.open() && rep.HighestRevision == r.last.Revision { // 已接收，等待结果
		if err := m.setRevision(ctx, tx, c, r, revApplying, "", ""); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE instances SET actual_state = ?, actual_version = ?, last_error = ?, applied_revision = ?, observed_seq = ?, status_at = ?
		WHERE id = ?`, rep.State, rep.FRPVersion, rep.LastError, applied, rep.HighestSeq, store.Millis(time.Now()), r.ID)
	if err != nil {
		return err
	}
	if r.ActualState != string(rep.State) || r.ActualVersion != rep.FRPVersion || r.LastError != rep.LastError || r.AppliedRevision != applied {
		c.instances[r.ID] = true
	}
	// 面板认为已生效，agent 实际使用的却是另一份（agent 的磁盘被还原）。
	if full && r.last.Status == revApplied && applied != r.last.Revision && !r.requested {
		if err := m.RequestDeploy(ctx, tx, r.ID, reasonReconcile); err != nil {
			return err
		}
	}
	if from != fromResult && !r.last.open() && !r.requested && rep.State == protocol.StateRunning && rep.FRPVersion != "" && rep.FRPVersion != r.DesiredVersion {
		// 迟到的版本若不是当前版本意图，不采纳；按当前目标重新下发。
		return m.RequestDeploy(ctx, tx, r.ID, reasonResync)
	}
	if r.Kind == protocol.KindFRPS && r.last.Reason == reasonUpgrade && !r.last.open() && r.last.Status != revApplied && rep.State == protocol.StateRunning {
		if err := m.resumeServerDependencies(ctx, tx, r.ID); err != nil {
			return err
		}
	}
	return m.alignDesired(ctx, tx, r, rep)
}

// outdated 判断上报是否早于已采用的状态。
//
// 结果可能延迟到达：面板恢复旧备份或连接中断后重发命令，agent 直接返回当时保存的结果，其中的状态早已过时。
// 因此序号相同时以主动上报为准；同一序号下，已生效的修订也不会变回更旧的。
func (r row) outdated(rep protocol.InstanceReport, from origin) bool {
	switch from {
	case fromHello:
		return false
	case fromResult, fromControlResult:
		return rep.HighestSeq <= r.observed
	default:
		return rep.HighestSeq < r.observed || (rep.HighestSeq == r.observed && rep.AppliedRevision < r.AppliedRevision)
	}
}

// alignDesired 在期望状态不一致、且没有命令在途时补发启停命令。限制频率，避免 agent 无法执行时反复下发。
func (m *Module) alignDesired(ctx context.Context, tx store.Querier, r row, rep protocol.InstanceReport) error {
	if rep.AppliedRevision == 0 || rep.DesiredState == r.DesiredState || r.last.open() || r.control != "" ||
		(r.requested && (r.reason == reasonResync || r.reason == reasonRedeploy)) { // 未结束的命令或即将进行的下发会带上期望状态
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
	return m.sendControl(ctx, q, nodeID, instanceID, action)
}

func (m *Module) sendControl(ctx context.Context, q store.Querier, nodeID, instanceID string, action protocol.ControlAction) error {
	seq, err := nextSeq(ctx, q, instanceID)
	if err != nil {
		return err
	}
	cmd, err := m.Gateway.Enqueue(ctx, q, nodeID, protocol.TypeInstanceControl, protocol.InstanceControl{InstanceID: instanceID, Seq: seq, Action: action})
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `UPDATE instances SET control_command_id = ? WHERE id = ?`, cmd, instanceID)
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
			return m.removeResult(ctx, tx, c, r, e)
		case ok && r.last.CommandID == e.ReplyTo:
			return m.applyResult(ctx, tx, c, r, e)
		}
		if ok, err := m.orphanResult(ctx, tx, c, nodeID, e); err != nil || ok {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE instances SET control_command_id = '' WHERE node_id = ? AND control_command_id = ?`, nodeID, e.ReplyTo); err != nil {
			return err
		}
		return m.controlResult(ctx, tx, c, nodeID, e)
	})
}

// removeResult 处理移除结果。失败后清空命令 ID，节点下次连接或管理员再次删除时重试。
func (m *Module) removeResult(ctx context.Context, tx store.Querier, c *change, r row, e protocol.Envelope) error {
	if e.Error == nil {
		c.removedID = r.ID
		return deleteRow(ctx, tx, r.ID)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE instances SET remove_command_id = '', last_error = ? WHERE id = ?`, "移除失败："+e.Error.Message, r.ID); err != nil {
		return err
	}
	rep, err := protocol.Decode[protocol.InstanceReport](e)
	if err == nil && rep.InstanceID == r.ID {
		if err := raiseSeq(ctx, tx, r.ID, rep.HighestSeq); err != nil {
			return err
		}
		if e.Error.Code == protocol.ErrStaleRevision { // 序号已提高，立即重新下发
			r.removeCmd = ""
			return m.ensureRemove(ctx, tx, r)
		}
	}
	c.events = append(c.events, nodeEvent{r.NodeID, protocol.Event{InstanceID: r.ID, Level: protocol.LevelError, Type: "instance.remove_failed",
		Message: fmt.Sprintf("移除“%s”失败，设备上的 frp 可能仍在运行：%s", r.Name, e.Error.Message), OccurredAt: time.Now().UTC()}})
	return nil
}

func (m *Module) applyResult(ctx context.Context, tx store.Querier, c *change, r row, e protocol.Envelope) error {
	res, decodeErr := protocol.Decode[protocol.ApplyResult](e)
	hasReport := decodeErr == nil && res.Report.InstanceID == r.ID
	if hasReport { // 先提高计数，重新下发时才会使用足够大的序号与修订号
		if err := m.raise(ctx, tx, c, &r, res.Report); err != nil {
			return err
		}
	}
	var err error
	switch {
	case e.Error == nil:
		open := r.last.open() // 已结束的修订收到重放的旧结果时，不能据此改写正在使用的修订
		err = m.setRevision(ctx, tx, c, r, revApplied, "", "")
		if err == nil && open {
			_, err = tx.ExecContext(ctx, `UPDATE instances SET applied_revision = ? WHERE id = ?`, r.last.Revision, r.ID)
			r.AppliedRevision = r.last.Revision
		}
	case e.Error.Code == protocol.ErrStaleRevision, e.Error.Code == protocol.ErrSuperseded, e.Error.Code == protocol.ErrExpired:
		if r.last.open() { // 没有执行。不重发这条命令，而是按当前的目标重新下发
			err = m.supersede(ctx, tx, r)
			c.instances[r.ID] = true
		}
	case e.Error.Code == protocol.ErrInterrupted:
		// agent 已恢复到切换前。自动重试一次；重试再中断则保持失败，避免有问题的配置反复触发。
		retry := r.last.open() && !r.requested && r.last.Reason != reasonInterrupted
		err = m.setRevision(ctx, tx, c, r, revFailed, e.Error.Code, e.Error.Message)
		if err == nil && retry && !r.Deleting {
			err = m.RequestDeploy(ctx, tx, r.ID, reasonInterrupted)
		}
	case e.Error.Code == protocol.ErrRolledBack:
		err = m.setRevision(ctx, tx, c, r, revRolledBack, e.Error.Code, e.Error.Message)
	default:
		err = m.setRevision(ctx, tx, c, r, revFailed, e.Error.Code, e.Error.Message)
	}
	if err != nil || !hasReport || r.Deleting {
		return err
	}
	if r, err = getRow(ctx, tx, r.ID); err != nil {
		return err
	}
	return m.report(ctx, tx, c, r, res.Report, false, fromResult)
}

// controlResult 处理启停命令的结果。
func (m *Module) controlResult(ctx context.Context, tx store.Querier, c *change, nodeID string, e protocol.Envelope) error {
	rep, err := protocol.Decode[protocol.InstanceReport](e)
	if err != nil || rep.InstanceID == "" {
		return nil // 不是实例命令的结果
	}
	r, err := getRow(ctx, tx, rep.InstanceID)
	if err == errNotFound || (err == nil && r.NodeID != nodeID) {
		return nil
	}
	if err != nil {
		return err
	}
	stale := e.Error != nil && e.Error.Code == protocol.ErrStaleRevision
	switch {
	case r.Deleting:
		return m.raise(ctx, tx, c, &r, rep)
	case stale:
		// 不重发被拒绝的启停：连同当前的期望状态重新下发，旧的意图不会重新生效。
		if err := m.raise(ctx, tx, c, &r, rep); err != nil {
			return err
		}
		c.instances[r.ID] = true
		return m.RequestDeploy(ctx, tx, r.ID, reasonResync)
	}
	if e.Error != nil && rep.LastError == "" && rep.HighestSeq >= r.observed {
		rep.LastError = e.Error.Message
		c.instances[r.ID] = true
		if _, err := tx.ExecContext(ctx, `UPDATE instances SET last_error = ? WHERE id = ?`, rep.LastError, r.ID); err != nil {
			return err
		}
	}
	return m.report(ctx, tx, c, r, rep, false, fromControlResult)
}
