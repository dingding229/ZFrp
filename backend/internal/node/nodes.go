package node

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"modernc.org/sqlite"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

// nodeView 对应 openapi 的 Node。
type nodeView struct {
	ID               string     `json:"id"`
	Name             string     `json:"name"`
	Role             string     `json:"role"`
	Remark           string     `json:"remark"`
	Hostname         string     `json:"hostname"`
	OS               string     `json:"os"`
	Arch             string     `json:"arch"`
	AgentVersion     string     `json:"agent_version"`
	Capabilities     []string   `json:"capabilities"`
	Online           bool       `json:"online"`
	CredentialStatus string     `json:"credential_status"`
	LastIP           string     `json:"last_ip"`
	LastSeenAt       *time.Time `json:"last_seen_at"`
	CreatedAt        time.Time  `json:"created_at"`
}

const nodeColumns = `n.id, n.name, n.role, n.remark, n.hostname, n.os, n.arch, n.agent_version, n.capabilities, n.last_ip, n.last_seen_at, n.created_at,
	EXISTS (SELECT 1 FROM node_credentials c WHERE c.node_id = n.id AND c.status = 'active')`

func (m *Module) queryNodes(ctx context.Context, q store.Querier, rest string, args ...any) ([]nodeView, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+nodeColumns+` FROM nodes n `+rest, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []nodeView{}
	for rows.Next() {
		var v nodeView
		var caps string
		var seen sql.NullInt64
		var created int64
		var active bool
		if err := rows.Scan(&v.ID, &v.Name, &v.Role, &v.Remark, &v.Hostname, &v.OS, &v.Arch, &v.AgentVersion, &caps, &v.LastIP, &seen, &created, &active); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(caps), &v.Capabilities); err != nil {
			return nil, err
		}
		if v.Capabilities == nil {
			v.Capabilities = []string{}
		}
		v.CreatedAt = store.FromMillis(created)
		if seen.Valid {
			t := store.FromMillis(seen.Int64)
			v.LastSeenAt = &t
		}
		v.CredentialStatus = "revoked"
		if active {
			v.CredentialStatus = "active"
		}
		if c := m.current(v.ID); c.active() {
			t := time.UnixMilli(c.lastMessage.Load()).UTC()
			v.Online, v.LastSeenAt = true, &t
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (m *Module) node(ctx context.Context, q store.Querier, id string) (nodeView, error) {
	list, err := m.queryNodes(ctx, q, `WHERE n.id = ?`, id)
	if err != nil {
		return nodeView{}, err
	}
	if len(list) == 0 {
		return nodeView{}, apierr.NotFound("节点")
	}
	return list[0], nil
}

func (v nodeView) export() Node {
	return Node{ID: v.ID, Name: v.Name, Role: v.Role, OS: v.OS, Arch: v.Arch, AgentVersion: v.AgentVersion,
		Capabilities: v.Capabilities, Online: v.Online, LastSeenAt: v.LastSeenAt}
}

func (m *Module) Get(ctx context.Context, id string) (Node, error) {
	return m.GetInTx(ctx, m.DB, id)
}

func (m *Module) GetInTx(ctx context.Context, q store.Querier, id string) (Node, error) {
	v, err := m.node(ctx, q, id)
	return v.export(), err
}

func (m *Module) List(ctx context.Context) ([]Node, error) {
	list, err := m.queryNodes(ctx, m.DB, `ORDER BY n.name COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	out := make([]Node, len(list))
	for i, v := range list {
		out[i] = v.export()
	}
	return out, nil
}

func (m *Module) handleList(w http.ResponseWriter, r *http.Request) error {
	page, err := httpapi.ParsePage(r)
	if err != nil {
		return err
	}
	query := r.URL.Query()
	where, args := `WHERE 1 = 1`, []any{}
	if role := query.Get("role"); role != "" {
		if !validRole(role) {
			return apierr.Validation(roleError("role"))
		}
		where, args = where+` AND n.role = ?`, append(args, role)
	}
	if v := query.Get("online"); v != "" {
		if v != "true" && v != "false" {
			return apierr.Validation(apierr.FieldError{Field: "online", Code: "invalid", Message: "必须是 true 或 false"})
		}
		online, err := json.Marshal(m.onlineIDs())
		if err != nil {
			return err
		}
		not := ""
		if v == "false" {
			not = "NOT "
		}
		where, args = where+` AND n.id `+not+`IN (SELECT value FROM json_each(?))`, append(args, string(online))
	}
	if s := strings.TrimSpace(query.Get("q")); s != "" {
		like := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s) + "%"
		where += ` AND (n.name LIKE ? ESCAPE '\' OR n.remark LIKE ? ESCAPE '\' OR n.hostname LIKE ? ESCAPE '\')`
		args = append(args, like, like, like)
	}
	var total int
	if err := m.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM nodes n `+where, args...).Scan(&total); err != nil {
		return err
	}
	items, err := m.queryNodes(r.Context(), m.DB, where+` ORDER BY n.name COLLATE NOCASE LIMIT ? OFFSET ?`, append(args, page.Size, page.Offset())...)
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, httpapi.Page[nodeView]{Items: items, Page: page.Page, PageSize: page.Size, Total: total})
}

func (m *Module) handleGet(w http.ResponseWriter, r *http.Request) error {
	v, err := m.node(r.Context(), m.DB, r.PathValue("id"))
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, v)
}

func (m *Module) handleUpdate(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Name   *string `json:"name"`
		Remark *string `json:"remark"`
	}
	if err := httpapi.ReadJSON(r, &in); err != nil {
		return err
	}
	var fields []apierr.FieldError
	if in.Name == nil && in.Remark == nil {
		return apierr.BadRequest("没有要修改的内容")
	}
	if in.Name != nil {
		*in.Name = strings.TrimSpace(*in.Name)
		fields = append(fields, checkName("name", *in.Name)...)
	}
	if in.Remark != nil && utf8.RuneCountInString(*in.Remark) > 500 {
		fields = append(fields, apierr.FieldError{Field: "remark", Code: "too_long", Message: "最多 500 个字符"})
	}
	if len(fields) > 0 {
		return apierr.Validation(fields...)
	}

	ctx, nodeID := r.Context(), r.PathValue("id")
	var v nodeView
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := m.node(ctx, tx, nodeID); err != nil {
			return err
		}
		if in.Name != nil {
			if taken, err := nameTaken(ctx, tx, *in.Name, nodeID); err != nil {
				return err
			} else if taken {
				return errNameTaken
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE nodes SET name = COALESCE(?, name), remark = COALESCE(?, remark), updated_at = ? WHERE id = ?`,
			in.Name, in.Remark, store.Millis(time.Now()), nodeID); err != nil {
			return err
		}
		var err error
		if v, err = m.node(ctx, tx, nodeID); err != nil {
			return err
		}
		return m.Audit.Record(ctx, tx, auth.AuditEntry{Actor: "admin", Action: "node.update", TargetType: "node", TargetID: nodeID,
			Detail: map[string]any{"name": v.Name, "remark": v.Remark}})
	})
	if err != nil {
		return err
	}
	m.publishNode(nodeID)
	return httpapi.WriteJSON(w, http.StatusOK, v)
}

func (m *Module) handleDelete(w http.ResponseWriter, r *http.Request) error {
	ctx, nodeID := r.Context(), r.PathValue("id")
	unlock, err := m.fence(ctx, nodeID)
	if err != nil {
		return err
	}
	defer unlock()
	var revoked []string
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		v, err := m.node(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		if revoked, err = revokeCredentials(ctx, tx, nodeID); err != nil {
			return err
		}
		// 是否仍有实例由外键判断，不直接查询其他模块的表。
		if _, err := tx.ExecContext(ctx, `DELETE FROM nodes WHERE id = ?`, nodeID); isConstraint(err) {
			return apierr.Conflict("node_in_use", "节点上仍有 frps 或 frpc，请先删除").WithCause(err)
		} else if err != nil {
			return err
		}
		if err := m.Audit.Record(ctx, tx, auth.AuditEntry{Actor: "admin", Action: "node.delete", TargetType: "node", TargetID: nodeID,
			Detail: map[string]any{"name": v.Name}}); err != nil {
			return err
		}
		m.cancelRevoked(nodeID, revoked)
		return nil
	})
	if err != nil {
		return err
	}
	m.disconnect(nodeID, revoked, protocol.CloseCredentialRevoked, "node deleted")
	m.publishNode(nodeID)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

var errNameTaken = apierr.Conflict("name_taken", "已有同名节点")

func nameTaken(ctx context.Context, q store.Querier, name, exceptID string) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM nodes WHERE name = ? COLLATE NOCASE AND id <> ?`, name, exceptID).Scan(&n)
	return n > 0, err
}

func checkName(field, name string) []apierr.FieldError {
	if n := utf8.RuneCountInString(name); n < 1 || n > maxNameLen {
		return []apierr.FieldError{{Field: field, Code: "length", Message: "长度为 1 至 64 个字符"}}
	}
	if strings.ContainsFunc(name, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return []apierr.FieldError{{Field: field, Code: "invalid", Message: "不能包含控制字符"}}
	}
	return nil
}

const maxNameLen = 64

func validRole(role string) bool { return role == "frps" || role == "frpc" || role == "hybrid" }

func roleError(field string) apierr.FieldError {
	return apierr.FieldError{Field: field, Code: "invalid", Message: "必须是 frps、frpc 或 hybrid"}
}

func isConstraint(err error) bool {
	const sqliteConstraint = 19 // 主错误码；扩展码的低 8 位与之相同
	e, ok := errors.AsType[*sqlite.Error](err)
	return ok && e.Code()&0xff == sqliteConstraint
}

func (m *Module) publishNode(nodeID string) {
	m.Bus.Publish(events.NodeChanged, nodeID, map[string]any{"online": m.Online(nodeID)})
}
