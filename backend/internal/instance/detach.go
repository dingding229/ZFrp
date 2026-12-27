package instance

import (
	"context"
	"database/sql"
	"encoding/json"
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
		// frpc 先于 frps 删除，保证 frpc_clients.frps_id 的 RESTRICT 外键不阻塞本次事务。
		if gone, err = queryRows(ctx, tx, "WHERE i.node_id = ? ORDER BY i.kind, i.id", nodeID); err != nil {
			return err
		}
		if err := checkDetachInstances(ctx, tx, nodeID, gone); err != nil {
			return err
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
		m.forgetRemovedStage(i.ID)
		m.Bus.Publish(events.InstanceChanged, i.ID, nil)
	}
	m.Bus.Publish(events.NodeChanged, nodeID, nil)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// checkDetachInstances 在吊销凭证或写入任何记录前，检查这次删除会遇到的 RESTRICT 依赖。
// 普通删除规则不变：只允许解除管理顺带处理被本节点待删除 frpc 卡住的 frps。
func checkDetachInstances(ctx context.Context, q store.Querier, nodeID string, gone []row) error {
	active := apierr.Conflict("instances_active", "请先处理阻止解除管理的实例、隧道或访问端")
	blocked := func(id, message string) {
		active.Fields = append(active.Fields, apierr.FieldError{Field: id, Code: "instances_active", Message: message})
	}
	if err := checkDetachClients(ctx, q, nodeID, gone, blocked); err != nil {
		return err
	}
	if err := checkDetachTunnels(ctx, q, nodeID, blocked); err != nil {
		return err
	}
	if len(active.Fields) > 0 {
		return active
	}
	return nil
}

func checkDetachClients(ctx context.Context, q store.Querier, nodeID string, gone []row, blocked func(string, string)) error {
	clients, err := q.QueryContext(ctx, `SELECT c.frps_id, s.name, i.id, i.name, i.node_id, i.deleting_at IS NOT NULL
		FROM instances s JOIN frpc_clients c ON c.frps_id = s.id JOIN instances i ON i.id = c.id
		WHERE s.node_id = ? ORDER BY c.frps_id, c.id`, nodeID)
	if err != nil {
		return err
	}
	defer clients.Close()
	attached := make(map[string]bool, len(gone))
	explained := make(map[string]bool, len(gone))
	for clients.Next() {
		var server, serverName, client, clientName, clientNode string
		var deleting bool
		if err := clients.Scan(&server, &serverName, &client, &clientName, &clientNode, &deleting); err != nil {
			return err
		}
		attached[server] = true
		switch {
		case clientNode != nodeID:
			blocked(client, fmt.Sprintf("其他节点上的 frpc“%s”（%s）仍连接 frps“%s”，请先完成该 frpc 的删除", clientName, client, serverName))
		case !deleting:
			blocked(client, fmt.Sprintf("frpc“%s”（%s）仍连接 frps“%s”且未进入删除中，请先删除该 frpc", clientName, client, serverName))
			explained[client] = true
		}
	}
	if err := clients.Err(); err != nil {
		return err
	}
	for _, i := range gone {
		if i.Deleting || explained[i.ID] || (i.Kind == protocol.KindFRPS && attached[i.ID]) {
			continue
		}
		blocked(i.ID, "“"+i.Name+"”尚未删除，请先删除该实例")
	}
	return nil
}

// 正常路径下，frpc 标记删除前已检查隧道和访问端。这里也拒绝异常遗留行，不能因外键错误
// 在调用 RevokeNode 后才回滚；否则旧凭证的连接可能已被取消。
func checkDetachTunnels(ctx context.Context, q store.Querier, nodeID string, blocked func(string, string)) error {
	deps, err := q.QueryContext(ctx, `SELECT i.id, i.name, '隧道', t.id, t.name FROM instances i
		JOIN tunnels t ON t.frpc_id = i.id WHERE i.node_id = ?1
		UNION ALL
		SELECT i.id, i.name, '访问端', v.id, v.name FROM instances i
		JOIN visitors v ON v.frpc_id = i.id WHERE i.node_id = ?1
		ORDER BY 1, 3, 4`, nodeID)
	if err != nil {
		return err
	}
	defer deps.Close()
	for deps.Next() {
		var client, clientName, kind, id, name string
		if err := deps.Scan(&client, &clientName, &kind, &id, &name); err != nil {
			return err
		}
		blocked(client, fmt.Sprintf("frpc“%s”（%s）仍有关联的%s“%s”（%s），请先删除该%s", clientName, client, kind, name, id, kind))
	}
	return deps.Err()
}
