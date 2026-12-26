package instance

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

// 面板没有记录、但节点上仍在运行的实例，通常出现在恢复旧备份之后。只登记，由管理员确认后移除。

// OrphanRef 标识一个面板没有记录的实例。
type OrphanRef struct{ NodeID, InstanceID string }

// OrphanInstances 返回全部未记录的实例，含已确认但还没有移除完成的，不含已解除管理、设备尚未再次出现的。
func (m *Module) OrphanInstances(ctx context.Context) ([]OrphanRef, error) {
	rows, err := m.DB.QueryContext(ctx, `SELECT node_id, instance_id FROM orphan_instances WHERE detached_at IS NULL ORDER BY node_id, instance_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrphanRef
	for rows.Next() {
		var r OrphanRef
		if err := rows.Scan(&r.NodeID, &r.InstanceID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// orphan 登记或刷新未记录的实例。hello 为假时只刷新已登记的。
func (m *Module) orphan(ctx context.Context, tx store.Querier, c *change, nodeID string, rep protocol.InstanceReport, hello bool) error {
	if rep.InstanceID == "" || (rep.Kind != protocol.KindFRPS && rep.Kind != protocol.KindFRPC) {
		return nil // 从未成功接受过下发的空实例
	}
	raw, err := json.Marshal(rep)
	if err != nil {
		return err
	}
	now := store.Millis(time.Now())
	var detached, resend bool
	err = tx.QueryRowContext(ctx, `SELECT detached_at IS NOT NULL, removing_at IS NOT NULL AND remove_command_id = '' FROM orphan_instances
		WHERE node_id = ? AND instance_id = ?`, nodeID, rep.InstanceID).Scan(&detached, &resend)
	found := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if found {
		// 解除管理的实例再次出现时，与其他未记录的实例一样等待管理员确认。
		if _, err := tx.ExecContext(ctx, `UPDATE orphan_instances SET kind = ?, report = ?, last_seen_at = ?, detached_at = NULL WHERE node_id = ? AND instance_id = ?`,
			rep.Kind, string(raw), now, nodeID, rep.InstanceID); err != nil {
			return err
		}
		if hello && resend { // 已确认移除，但命令因恢复备份而作废
			return m.removeOrphan(ctx, tx, nodeID, rep.InstanceID, rep.HighestSeq)
		}
	} else if hello {
		if _, err := tx.ExecContext(ctx, `INSERT INTO orphan_instances (node_id, instance_id, kind, report, first_seen_at, last_seen_at) VALUES (?, ?, ?, ?, ?, ?)`,
			nodeID, rep.InstanceID, rep.Kind, string(raw), now, now); err != nil {
			return err
		}
	}
	if found && !detached || !found && !hello {
		return nil
	}
	c.events = append(c.events, nodeEvent{nodeID, protocol.Event{InstanceID: rep.InstanceID, Level: protocol.LevelWarning, Type: "instance.orphan_found",
		Message: fmt.Sprintf("节点上有面板没有记录的 %s 实例 %s，不会自动移除，请检查设备端状态并确认是否移除", rep.Kind, rep.InstanceID), OccurredAt: time.Now().UTC()}})
	return nil
}

// forgetOrphans 清除 agent 上已不存在的登记。已下发移除命令的以命令结果为准。
func forgetOrphans(ctx context.Context, tx store.Querier, nodeID string, reports []protocol.InstanceReport) error {
	ids := make([]string, len(reports))
	for i, r := range reports {
		ids[i] = r.InstanceID
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM orphan_instances WHERE node_id = ? AND remove_command_id = ''
		AND instance_id NOT IN (SELECT value FROM json_each(?))`, nodeID, string(raw))
	return err
}

// removeOrphan 以大于 agent 所见最大值的序号下发移除命令。
func (m *Module) removeOrphan(ctx context.Context, tx store.Querier, nodeID, instanceID string, highest int64) error {
	cmd, err := m.Gateway.Enqueue(ctx, tx, nodeID, protocol.TypeInstanceRemove, protocol.InstanceRemove{InstanceID: instanceID, Seq: highest + 1})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE orphan_instances SET removing_at = COALESCE(removing_at, ?), remove_command_id = ? WHERE node_id = ? AND instance_id = ?`,
		store.Millis(time.Now()), cmd, nodeID, instanceID)
	return err
}

// orphanResult 处理未记录实例的移除结果，不是此类命令时返回 false。
func (m *Module) orphanResult(ctx context.Context, tx store.Querier, c *change, nodeID string, e protocol.Envelope) (bool, error) {
	if e.ReplyTo == "" {
		return false, nil
	}
	var id string
	err := tx.QueryRowContext(ctx, `SELECT instance_id FROM orphan_instances WHERE node_id = ? AND remove_command_id = ?`, nodeID, e.ReplyTo).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if e.Error == nil {
		_, err = tx.ExecContext(ctx, `DELETE FROM orphan_instances WHERE node_id = ? AND instance_id = ?`, nodeID, id)
		return true, err
	}
	if rep, err := protocol.Decode[protocol.InstanceReport](e); err == nil && rep.InstanceID == id && e.Error.Code == protocol.ErrStaleRevision {
		return true, m.removeOrphan(ctx, tx, nodeID, id, rep.HighestSeq)
	}
	c.events = append(c.events, nodeEvent{nodeID, protocol.Event{InstanceID: id, Level: protocol.LevelError, Type: "instance.orphan_remove_failed",
		Message: fmt.Sprintf("移除未记录的实例 %s 失败：%s", id, e.Error.Message), OccurredAt: time.Now().UTC()}})
	_, err = tx.ExecContext(ctx, `UPDATE orphan_instances SET removing_at = NULL, remove_command_id = '' WHERE node_id = ? AND instance_id = ?`, nodeID, id)
	return true, err
}

type orphanView struct {
	InstanceID  string         `json:"instance_id"`
	Name        string         `json:"name"`
	Kind        protocol.Kind  `json:"kind"`
	State       protocol.State `json:"state"`
	Version     string         `json:"version"`
	Removing    bool           `json:"removing"`
	DetachedAt  *time.Time     `json:"detached_at"`
	FirstSeenAt time.Time      `json:"first_seen_at"`
	LastSeenAt  time.Time      `json:"last_seen_at"`
}

func (m *Module) handleOrphans(w http.ResponseWriter, r *http.Request) error {
	ctx, nodeID := r.Context(), r.PathValue("id")
	if _, err := m.Nodes.Get(ctx, nodeID); err != nil {
		return err
	}
	rows, err := m.DB.QueryContext(ctx, `SELECT instance_id, name, kind, report, removing_at IS NOT NULL, detached_at, first_seen_at, last_seen_at
		FROM orphan_instances WHERE node_id = ? ORDER BY first_seen_at, instance_id`, nodeID)
	if err != nil {
		return err
	}
	defer rows.Close()
	online := m.Gateway.Online(nodeID)
	items := []orphanView{}
	for rows.Next() {
		var v orphanView
		var raw []byte
		var first, last int64
		var detached sql.NullInt64
		if err := rows.Scan(&v.InstanceID, &v.Name, &v.Kind, &raw, &v.Removing, &detached, &first, &last); err != nil {
			return err
		}
		var rep protocol.InstanceReport
		if err := json.Unmarshal(raw, &rep); err != nil {
			return err
		}
		v.State, v.Version = rep.State, rep.FRPVersion
		if !online {
			v.State = "unknown"
		}
		if detached.Valid {
			t := store.FromMillis(detached.Int64)
			v.DetachedAt = &t
		}
		v.FirstSeenAt, v.LastSeenAt = store.FromMillis(first), store.FromMillis(last)
		items = append(items, v)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (m *Module) handleRemoveOrphan(w http.ResponseWriter, r *http.Request) error {
	ctx, nodeID, id := r.Context(), r.PathValue("id"), r.PathValue("instance_id")
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		var raw []byte
		var removing, detached bool
		err := tx.QueryRowContext(ctx, `SELECT report, removing_at IS NOT NULL, detached_at IS NOT NULL FROM orphan_instances
			WHERE node_id = ? AND instance_id = ?`, nodeID, id).Scan(&raw, &removing, &detached)
		if errors.Is(err, sql.ErrNoRows) {
			return apierr.NotFound("未记录的实例")
		}
		if err != nil || removing {
			return err
		}
		if detached {
			return apierr.Conflict("detached", "已解除管理，设备重新接入后才能移除")
		}
		var rep protocol.InstanceReport
		if err := json.Unmarshal(raw, &rep); err != nil {
			return err
		}
		if err := m.removeOrphan(ctx, tx, nodeID, id, rep.HighestSeq); err != nil {
			return err
		}
		return m.Audit.Record(ctx, tx, auth.AuditEntry{Actor: "admin", Action: "instance.remove_orphan", TargetType: "instance", TargetID: id,
			Detail: map[string]any{"node_id": nodeID, "kind": rep.Kind}})
	})
	if err != nil {
		return err
	}
	m.Bus.Publish(events.NodeChanged, nodeID, nil)
	w.WriteHeader(http.StatusAccepted)
	return nil
}
