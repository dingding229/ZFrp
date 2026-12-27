package instance

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/id"
	"github.com/dingding229/ZFrp/backend/internal/store"
	"github.com/dingding229/ZFrp/backend/internal/version"
)

// 修订状态，与 config_revisions.status 一致。
const (
	revPending    = "pending"
	revApplying   = "applying"
	revApplied    = "applied"
	revRolledBack = "rolled_back"
	revFailed     = "failed"
	revSuperseded = "superseded"
)

const (
	reasonRedeploy    = "instance.redeploy" // 内容未变也生成新修订
	reasonReconcile   = "instance.reconcile"
	reasonInterrupted = "instance.retry_interrupted" // agent 在切换中途重启后的唯一一次自动重试
	reasonResync      = "instance.resync"            // 序号落后于 agent，内容未变也要用新序号重新下发，使期望状态生效
)

const keepRevisions = 50

var errNotFound = apierr.NotFound("实例")

// row 是实例及其最新修订。
type row struct {
	Instance
	requested bool
	reason    string
	note      string
	failed    bool      // 登记的改动没能生成修订
	request   int64     // 登记的序号
	restored  bool      // 曾经恢复备份，记录可能比设备旧
	since     time.Time // 登记时间
	resultAt  time.Time // 最近一次没有生成修订就得出结论的时间
	removeCmd string
	control   string   // 还没有结果的启停命令
	observed  int64    // 已采用的上报对应的命令序号
	last      revision // Revision 为 0 表示还没有修订
}

type revision struct {
	Revision  int64
	Digest    string
	Status    string
	Reason    string
	CommandID string
	LinkKey   string
	Error     string
	CreatedAt time.Time
	EndedAt   time.Time
}

func (r revision) open() bool { return r.Status == revPending || r.Status == revApplying }

const selectRow = `
SELECT i.id, i.node_id, i.kind, i.name, i.desired_state, i.desired_version, i.actual_state, i.actual_version,
       i.latest_revision, i.applied_revision, i.last_error, i.status_at, i.deleting_at,
       i.deploy_requested_at IS NOT NULL, i.deploy_reason, i.deploy_note,
       i.deploy_failed, i.deploy_request, i.restored, COALESCE(i.deploy_requested_at, 0), COALESCE(i.deploy_result_at, 0), i.remove_command_id, i.control_command_id, i.observed_seq,
       COALESCE(r.revision, 0), COALESCE(r.content_sha256, ''), COALESCE(r.status, ''), COALESCE(r.reason, ''), COALESCE(r.command_id, ''),
       COALESCE(r.link_key, ''), COALESCE(r.error_message, ''), COALESCE(r.created_at, 0), COALESCE(r.finished_at, 0)
FROM instances i
LEFT JOIN config_revisions r ON r.instance_id = i.id
     AND r.revision = (SELECT MAX(revision) FROM config_revisions WHERE instance_id = i.id)`

func queryRows(ctx context.Context, q store.Querier, where string, args ...any) ([]row, error) {
	rows, err := q.QueryContext(ctx, selectRow+" "+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []row
	for rows.Next() {
		var r row
		var statusAt, deletingAt sql.NullInt64
		var created, ended, since, resultAt int64
		if err := rows.Scan(&r.ID, &r.NodeID, &r.Kind, &r.Name, &r.DesiredState, &r.DesiredVersion, &r.ActualState, &r.ActualVersion,
			&r.LatestRevision, &r.AppliedRevision, &r.LastError, &statusAt, &deletingAt,
			&r.requested, &r.reason, &r.note, &r.failed, &r.request, &r.restored, &since, &resultAt, &r.removeCmd, &r.control, &r.observed,
			&r.last.Revision, &r.last.Digest, &r.last.Status, &r.last.Reason, &r.last.CommandID, &r.last.LinkKey, &r.last.Error, &created, &ended); err != nil {
			return nil, err
		}
		if statusAt.Valid {
			t := store.FromMillis(statusAt.Int64)
			r.StatusAt = &t
		}
		if deletingAt.Valid {
			t := store.FromMillis(deletingAt.Int64)
			r.Deleting, r.DeletingAt = true, &t
		}
		r.since, r.resultAt = store.FromMillis(since), store.FromMillis(resultAt)
		r.last.CreatedAt, r.last.EndedAt = store.FromMillis(created), store.FromMillis(ended)
		r.Sync = r.sync()
		out = append(out, r)
	}
	return out, rows.Err()
}

func getRow(ctx context.Context, q store.Querier, id string) (row, error) {
	rows, err := queryRows(ctx, q, "WHERE i.id = ?", id)
	if err != nil {
		return row{}, err
	}
	if len(rows) == 0 {
		return row{}, errNotFound
	}
	return rows[0], nil
}

func (r row) sync() Sync {
	s := Sync{Status: "pending", LatestRevision: r.LatestRevision, AppliedRevision: r.AppliedRevision}
	switch {
	case r.last.Status == revApplying:
		s.Status = "applying"
	case r.requested:
		s.Error = r.note
	case r.last.Status == revApplied && r.AppliedRevision == r.LatestRevision:
		s.Status = "synced"
	case r.last.Status == revFailed, r.last.Status == revRolledBack:
		s.Status, s.Error = "failed", r.last.Error
	}
	return s
}

func (m *Module) Get(ctx context.Context, id string) (Instance, error) {
	r, err := getRow(ctx, m.DB, id)
	if err != nil {
		return Instance{}, err
	}
	n, err := m.Nodes.Get(ctx, r.NodeID)
	if err != nil {
		return Instance{}, err
	}
	r.NodeName = n.Name
	return m.withStage(r), nil
}

func (m *Module) Lookup(ctx context.Context, q store.Querier, id string) (Instance, error) {
	r, err := getRow(ctx, q, id)
	return m.withStage(r), err
}

func (m *Module) List(ctx context.Context) ([]Instance, error) {
	rows, err := queryRows(ctx, m.DB, "ORDER BY i.created_at, i.id")
	if err != nil {
		return nil, err
	}
	nodes, err := m.Nodes.List(ctx)
	if err != nil {
		return nil, err
	}
	names := make(map[string]string, len(nodes))
	for _, n := range nodes {
		names[n.ID] = n.Name
	}
	out := make([]Instance, len(rows))
	for i, r := range rows {
		out[i] = m.withStage(r)
		out[i].NodeName = names[r.NodeID]
	}
	return out, nil
}

func (m *Module) Create(ctx context.Context, q store.Querier, in NewInstance) (Instance, error) {
	if in.Version == "" {
		in.Version = version.BaselineFRP
	}
	if !frpbin.ValidVersion(in.Version) {
		return Instance{}, apierr.Validation(apierr.FieldError{Field: "frp_version", Code: "invalid", Message: "版本号格式应为 0.72.1"})
	}
	if in.InitialState == "" {
		in.InitialState = protocol.DesiredRunning
	}
	insID, now := id.New(id.Instance), store.Millis(time.Now())
	_, err := q.ExecContext(ctx, `INSERT INTO instances (id, node_id, kind, name, desired_version, desired_state, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, insID, in.NodeID, in.Kind, in.Name, in.Version, in.InitialState, now, now)
	if err != nil {
		return Instance{}, nameConflict(err)
	}
	r, err := getRow(ctx, q, insID)
	return r.Instance, err
}

func (m *Module) Rename(ctx context.Context, q store.Querier, id, name string) error {
	_, err := q.ExecContext(ctx, `UPDATE instances SET name = ?, updated_at = ? WHERE id = ?`, name, store.Millis(time.Now()), id)
	return nameConflict(err)
}

func nameConflict(err error) error {
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: instances.node_id, instances.kind, instances.name") {
		return &apierr.Error{Status: http.StatusConflict, Code: "name_conflict", Message: "该节点上已有同名实例",
			Fields: []apierr.FieldError{{Field: "name", Code: "name_conflict", Message: "名称已被使用"}}}
	}
	return err
}

// RequestDeploy 只登记改动，由 Run 合并后生成修订。登记与业务改动在同一事务，不会丢失。
func (m *Module) RequestDeploy(ctx context.Context, q store.Querier, instanceID, reason string) error {
	if IsPreview(ctx) {
		return nil
	}
	res, err := q.ExecContext(ctx, `UPDATE instances SET
		deploy_reason = CASE WHEN ?3 = ?1 THEN ?1
			WHEN deploy_requested_at IS NOT NULL AND deploy_reason IN (?1, ?2) THEN deploy_reason ELSE ?3 END,
		deploy_requested_at = COALESCE(deploy_requested_at, ?4), deploy_note = '', deploy_failed = 0,
		deploy_request = deploy_request + 1
		WHERE id = ?5 AND deleting_at IS NULL`, reasonRedeploy, reasonResync, reason, store.Millis(time.Now()), instanceID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, errNotFound)
	}
	AfterCommit(ctx, m.poke)
	return nil
}

// Delete 标记删除并通知 agent 停止进程、清理文件；agent 确认后才删除行。
func (m *Module) Delete(ctx context.Context, q store.Querier, id string) error {
	r, err := getRow(ctx, q, id)
	if err != nil {
		return err
	}
	if r.Deleting {
		return m.ensureRemove(ctx, q, r) // 上次移除失败时，再次删除即重试
	}
	if r.LatestRevision == 0 && !r.restored { // 从未下发，agent 上没有它
		return deleteRow(ctx, q, id)
	}
	now := store.Millis(time.Now())
	if _, err = q.ExecContext(ctx, `UPDATE instances SET deleting_at = ?, deploy_requested_at = NULL, updated_at = ? WHERE id = ?`, now, now, id); err != nil {
		return err
	}
	return m.ensureRemove(ctx, q, r)
}

// ensureRemove 下发移除命令；已有未结束的则等待它的结果。
func (m *Module) ensureRemove(ctx context.Context, q store.Querier, r row) error {
	if r.removeCmd != "" {
		return nil
	}
	seq, err := nextSeq(ctx, q, r.ID)
	if err != nil {
		return err
	}
	cmd, err := m.Gateway.Enqueue(ctx, q, r.NodeID, protocol.TypeInstanceRemove, protocol.InstanceRemove{InstanceID: r.ID, Seq: seq})
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `UPDATE instances SET remove_command_id = ? WHERE id = ?`, cmd, r.ID)
	return err
}

// ResetAfterRestore 在恢复备份的事务中调用。备份时刻未结束的命令已全部作废且不会再有结果，
// 因此结束进行中的修订并登记重新下发；正在移除的在节点重新连接后重新下发移除命令，不会重新下发配置。
// 备份可能早于首次下发，此后删除任何实例都要等设备确认。
// 新的序号与修订号在节点连接时按设备见过的最大值提高。只改动本模块的表，可以重复调用。
func ResetAfterRestore(ctx context.Context, q store.Querier) error {
	now := store.Millis(time.Now())
	for _, s := range []struct {
		query string
		args  []any
	}{
		{`UPDATE config_revisions SET status = 'superseded', error_code = 'restored', finished_at = ? WHERE status IN ('pending', 'applying')`, []any{now}},
		{`UPDATE instances SET remove_command_id = '', control_command_id = '', restored = 1`, nil},
		{`UPDATE orphan_instances SET remove_command_id = ''`, nil},
		{`UPDATE instances SET deploy_requested_at = COALESCE(deploy_requested_at, ?), deploy_reason = ?, deploy_note = '', deploy_failed = 0,
			deploy_request = deploy_request + 1 WHERE deleting_at IS NULL`,
			[]any{now, reasonResync}},
	} {
		if _, err := q.ExecContext(ctx, s.query, s.args...); err != nil {
			return err
		}
	}
	return nil
}

// nextSeq 分配命令序号，同一实例的所有命令共用。
func nextSeq(ctx context.Context, q store.Querier, instanceID string) (seq int64, err error) {
	err = q.QueryRowContext(ctx, `UPDATE instances SET latest_seq = latest_seq + 1 WHERE id = ? RETURNING latest_seq`, instanceID).Scan(&seq)
	return seq, err
}

// raiseSeq 把计数提高到 agent 见过的最大值，之后分配的序号才会被接受。它与 observed_seq 不同：
// 已分配的序号 agent 可能还没收到，不能用来判断上报的新旧。
func raiseSeq(ctx context.Context, q store.Querier, instanceID string, highest int64) error {
	_, err := q.ExecContext(ctx, `UPDATE instances SET latest_seq = ? WHERE id = ? AND latest_seq < ?`, highest, instanceID, highest)
	return err
}

func deleteRow(ctx context.Context, q store.Querier, id string) error {
	_, err := q.ExecContext(ctx, `DELETE FROM instances WHERE id = ?`, id)
	return err
}

// setRevision 结束或推进一个修订。只改动仍在进行中的，重复的结果没有影响。
func setRevision(ctx context.Context, q store.Querier, instanceID string, rev int64, status string, code protocol.ErrorCode, msg string) (bool, error) {
	var finished any
	if status != revApplying {
		finished = store.Millis(time.Now())
	}
	res, err := q.ExecContext(ctx, `UPDATE config_revisions SET status = ?, error_code = ?, error_message = ?, finished_at = ?
		WHERE instance_id = ? AND revision = ? AND status IN ('pending', 'applying') AND status <> ?`,
		status, code, msg, finished, instanceID, rev, status)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// prune 只保留最近的修订与正在使用的修订。
func prune(ctx context.Context, q store.Querier, instanceID string, applied int64) error {
	_, err := q.ExecContext(ctx, `DELETE FROM config_revisions WHERE instance_id = ? AND revision <> ? AND status NOT IN ('pending', 'applying')
		AND revision NOT IN (SELECT revision FROM config_revisions WHERE instance_id = ? ORDER BY revision DESC LIMIT ?)`,
		instanceID, applied, instanceID, keepRevisions)
	return err
}
