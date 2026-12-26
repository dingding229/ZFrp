package instance

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

// handleDetach 解除对一台永久失联设备的管理，使等待它确认的删除得以结束。
//
// 它不代表设备已清理：实例转为“未记录的实例”，保留 ID、名称与最大序号；凭证被吊销，未结束的命令作废。
// 设备再次出现时，这些实例仍由管理员确认后才移除，不会自动恢复或删除。
func (m *Module) handleDetach(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		ConfirmName string `json:"confirm_name"`
	}
	if err := httpapi.ReadJSON(r, &in); err != nil {
		return err
	}
	revoker, ok := m.Gateway.(NodeRevoker)
	if !ok {
		return apierr.NotImplemented("node.revoke")
	}
	ctx, nodeID := r.Context(), r.PathValue("id")
	n, err := m.Nodes.Get(ctx, nodeID)
	if err != nil {
		return err
	}
	if in.ConfirmName != n.Name {
		return apierr.Validation(apierr.FieldError{Field: "confirm_name", Code: "invalid", Message: "请输入节点名称以确认"})
	}
	var gone []row
	var after func()
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if m.Gateway.Online(nodeID) {
			return apierr.Conflict("node_online", "节点在线，请直接删除实例，由设备完成清理")
		}
		var err error
		if gone, err = queryRows(ctx, tx, "WHERE i.node_id = ? ORDER BY i.id", nodeID); err != nil {
			return err
		}
		// 先正常删除，才能保证没有 frpc、隧道仍依赖它们。
		active := apierr.Conflict("instances_active", "请先删除该节点上的全部 frps 与 frpc")
		for _, i := range gone {
			if !i.Deleting {
				active.Fields = append(active.Fields, apierr.FieldError{Field: i.ID, Code: "instances_active", Message: "“" + i.Name + "”尚未删除"})
			}
		}
		if len(active.Fields) > 0 {
			return active
		}
		if after, err = revoker.RevokeNode(ctx, tx, nodeID); err != nil {
			return err
		}
		now := store.Millis(time.Now())
		list := make([]map[string]any, len(gone))
		for n, i := range gone {
			list[n] = map[string]any{"id": i.ID, "name": i.Name, "kind": i.Kind}
			var seq int64
			if err := tx.QueryRowContext(ctx, `SELECT latest_seq FROM instances WHERE id = ?`, i.ID).Scan(&seq); err != nil {
				return err
			}
			raw, err := json.Marshal(protocol.InstanceReport{InstanceID: i.ID, Kind: i.Kind, State: "unknown", DesiredState: i.DesiredState,
				FRPVersion: i.ActualVersion, HighestRevision: i.LatestRevision, HighestSeq: seq})
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO orphan_instances (node_id, instance_id, name, kind, report, first_seen_at, last_seen_at)
				VALUES (?, ?, ?, ?, ?, ?, ?)`, nodeID, i.ID, i.Name, i.Kind, string(raw), now, now); err != nil {
				return err
			}
			if err := deleteRow(ctx, tx, i.ID); err != nil {
				return err
			}
		}
		// 早先登记、确认移除但没有执行的同样处理。
		if _, err := tx.ExecContext(ctx, `UPDATE orphan_instances SET removing_at = NULL, remove_command_id = '', detached_at = ? WHERE node_id = ?`, now, nodeID); err != nil {
			return err
		}
		return m.Audit.Record(ctx, tx, auth.AuditEntry{Actor: "admin", Action: "node.detach", TargetType: "node", TargetID: nodeID,
			Detail: map[string]any{"name": n.Name, "instances": list}})
	})
	if err != nil {
		return err
	}
	after()
	for _, i := range gone {
		m.Bus.Publish(events.InstanceChanged, i.ID, nil)
	}
	m.Bus.Publish(events.NodeChanged, nodeID, nil)
	w.WriteHeader(http.StatusNoContent)
	return nil
}
