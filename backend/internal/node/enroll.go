package node

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/id"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const defaultEnrollMinutes = 30

// errEnrollment 对无效、过期、已使用一视同仁，不透露注册码曾经存在。
var errEnrollment = apierr.New(http.StatusUnauthorized, "invalid_enrollment", "注册码无效、已过期或已被使用")

// enrollment 对应 openapi 的 Enrollment。
type enrollment struct {
	ID         string    `json:"id"`
	NodeID     *string   `json:"node_id"`
	NodeName   string    `json:"node_name"`
	Role       string    `json:"role"`
	Status     string    `json:"status"`
	UsedNodeID *string   `json:"used_node_id"`
	ExpiresAt  time.Time `json:"expires_at"`
	CreatedAt  time.Time `json:"created_at"`
}

// newCode 生成 160 位随机注册码，只含小写字母与数字，可直接用于命令行。
func newCode() string {
	const alphabet = "0123456789abcdefghjkmnpqrstvwxyz" // 恰好 32 个，取低 5 位不产生偏差
	b := make([]byte, 32)
	rand.Read(b)
	for i := range b {
		b[i] = alphabet[b[i]&31]
	}
	return string(b)
}

func hashCode(code string) []byte {
	sum := sha256.Sum256([]byte(code))
	return sum[:]
}

func (m *Module) handleListEnrollments(w http.ResponseWriter, r *http.Request) error {
	rows, err := m.DB.QueryContext(r.Context(), `SELECT id, node_id, node_name, role, used_at IS NOT NULL, used_node_id, expires_at, created_at
		FROM enrollments ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []enrollment{}
	for rows.Next() {
		var e enrollment
		var used bool
		var expires, created int64
		if err := rows.Scan(&e.ID, &e.NodeID, &e.NodeName, &e.Role, &used, &e.UsedNodeID, &expires, &created); err != nil {
			return err
		}
		e.ExpiresAt, e.CreatedAt = store.FromMillis(expires), store.FromMillis(created)
		switch {
		case used:
			e.Status = "used"
		case !time.Now().Before(e.ExpiresAt):
			e.Status = "expired"
		default:
			e.Status = "pending"
		}
		items = append(items, e)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (m *Module) handleCreateEnrollment(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		NodeName         string `json:"node_name"`
		Role             string `json:"role"`
		NodeID           string `json:"node_id"`
		ExpiresInMinutes *int   `json:"expires_in_minutes"`
		AllowInsecure    bool   `json:"allow_insecure"`
	}
	if err := httpapi.ReadJSON(r, &in); err != nil {
		return err
	}
	in.NodeName = strings.TrimSpace(in.NodeName)
	minutes := defaultEnrollMinutes
	var fields []apierr.FieldError
	if in.ExpiresInMinutes != nil {
		if minutes = *in.ExpiresInMinutes; minutes < 5 || minutes > 1440 {
			fields = append(fields, apierr.FieldError{Field: "expires_in_minutes", Code: "out_of_range", Message: "取值范围为 5 至 1440"})
		}
	}
	if in.NodeID != "" {
		if in.NodeName != "" || in.Role != "" {
			fields = append(fields, apierr.FieldError{Field: "node_id", Code: "exclusive", Message: "重新接入时只填 node_id"})
		}
	} else {
		fields = append(fields, checkName("node_name", in.NodeName)...)
		if !validRole(in.Role) {
			fields = append(fields, roleError("role"))
		}
	}
	if len(fields) > 0 {
		return apierr.Validation(fields...)
	}

	ctx := r.Context()
	panel, err := m.panelURL(r)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	e := enrollment{ID: id.New(id.Enrollment), NodeName: in.NodeName, Role: in.Role, Status: "pending",
		CreatedAt: now, ExpiresAt: now.Add(time.Duration(minutes) * time.Minute)}
	code := newCode()
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if in.NodeID != "" {
			v, err := m.node(ctx, tx, in.NodeID)
			if err != nil {
				return err
			}
			e.NodeID, e.NodeName, e.Role = &v.ID, v.Name, v.Role
		} else if taken, err := nameTaken(ctx, tx, in.NodeName, ""); err != nil {
			return err
		} else if taken {
			return errNameTaken
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO enrollments (id, code_hash, node_id, node_name, role, expires_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			e.ID, hashCode(code), e.NodeID, e.NodeName, e.Role, store.Millis(e.ExpiresAt), store.Millis(e.CreatedAt)); err != nil {
			return err
		}
		return m.Audit.Record(ctx, tx, auth.AuditEntry{Actor: "admin", Action: "enrollment.create", TargetType: "enrollment", TargetID: e.ID,
			Detail: map[string]any{"node_name": e.NodeName, "role": e.Role, "node_id": in.NodeID, "expires_in_minutes": minutes, "allow_insecure": in.AllowInsecure}})
	})
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusCreated, map[string]any{
		"enrollment": e, "code": code, "install_command": installCommand(panel, in.AllowInsecure), "compose": composeExample(panel, code, in.AllowInsecure)})
}

// handleDeleteEnrollment 作废注册码。已完成的接入不受影响，要断开节点请吊销凭证。
func (m *Module) handleDeleteEnrollment(w http.ResponseWriter, r *http.Request) error {
	ctx, enrollID := r.Context(), r.PathValue("id")
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM enrollments WHERE id = ?`, enrollID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return apierr.NotFound("注册码")
		}
		return m.Audit.Record(ctx, tx, auth.AuditEntry{Actor: "admin", Action: "enrollment.delete", TargetType: "enrollment", TargetID: enrollID})
	})
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (m *Module) handleEnroll(w http.ResponseWriter, r *http.Request) error {
	var in protocol.EnrollRequest
	// 与协议其他消息一样忽略未知字段，因此不使用 httpapi.ReadJSON。
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		return apierr.BadRequest("请求体不是有效的 JSON").WithCause(err)
	}
	hash, err := decodeHash(in.SecretSHA256)
	if err != nil {
		return apierr.Validation(apierr.FieldError{Field: "secret_sha256", Code: "invalid", Message: "必须是 64 位小写十六进制"})
	}
	ctx := r.Context()
	// 重新接入会作废现有凭证，须先等旧连接的消息处理完。注册码对应的节点创建后不变，因此可以在事务之外读取。
	var target string
	err = m.DB.QueryRowContext(ctx, `SELECT CASE WHEN used_at IS NULL THEN COALESCE(node_id, '') ELSE '' END
		FROM enrollments WHERE code_hash = ? AND expires_at > ? AND (
			used_at IS NULL OR
			(used_at IS NOT NULL AND used_secret_hash IS ? AND EXISTS (
				SELECT 1 FROM node_credentials WHERE node_id = used_node_id AND secret_hash = ? AND status = 'active'))
		)`, hashCode(in.Code), store.Millis(time.Now()), hash, hash).Scan(&target)
	if errors.Is(err, sql.ErrNoRows) {
		return errEnrollment
	}
	if err != nil {
		return err
	}
	if target != "" {
		unlock, err := m.fence(ctx, target)
		if err != nil {
			return err
		}
		defer unlock()
	}
	var out protocol.EnrollResponse
	var revoked []string
	created := false
	err = m.DB.Tx(ctx, func(tx *sql.Tx) (err error) { // 事务开始即持有写锁，并发请求依次执行
		out, revoked, created, err = m.enroll(ctx, tx, in, hash)
		if err == nil {
			m.cancelRevoked(out.NodeID, revoked)
		}
		return err
	})
	if err != nil {
		return err
	}
	if created {
		m.disconnect(out.NodeID, revoked, protocol.CloseCredentialRevoked, "node re-enrolled")
		m.recordEvent(ctx, out.NodeID, protocol.LevelInfo, "node.enrolled", "节点已接入")
		m.publishNode(out.NodeID)
	}
	return httpapi.WriteJSON(w, http.StatusOK, out)
}

func (m *Module) enroll(ctx context.Context, tx *sql.Tx, in protocol.EnrollRequest, hash []byte) (out protocol.EnrollResponse, revoked []string, created bool, err error) {
	var enrollID, name, role string
	var target, usedNode sql.NullString
	var expires int64
	var usedAt sql.NullInt64
	var sameSecret bool
	err = tx.QueryRowContext(ctx, `SELECT id, node_id, node_name, role, expires_at, used_at, used_node_id, used_secret_hash IS ? FROM enrollments WHERE code_hash = ?`,
		hash, hashCode(in.Code)).Scan(&enrollID, &target, &name, &role, &expires, &usedAt, &usedNode, &sameSecret)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil, false, errEnrollment
	}
	if err != nil {
		return out, nil, false, err
	}

	now := store.Millis(time.Now())
	if now >= expires {
		return out, nil, false, errEnrollment
	}
	if usedAt.Valid {
		// 响应丢失后的重试：同一密钥、注册码未过期且凭证仍有效时返回相同结果，否则注册码视为已用。
		if !sameSecret || !usedNode.Valid {
			return out, nil, false, errEnrollment
		}
		err := tx.QueryRowContext(ctx, `SELECT n.id, n.name FROM nodes n JOIN node_credentials c ON c.node_id = n.id
			WHERE n.id = ? AND c.secret_hash = ? AND c.status = 'active'`, usedNode.String, hash).Scan(&out.NodeID, &out.NodeName)
		if errors.Is(err, sql.ErrNoRows) {
			return out, nil, false, errEnrollment
		}
		return out, nil, false, err
	}

	var reused int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM node_credentials WHERE secret_hash = ?`, hash).Scan(&reused); err != nil {
		return out, nil, false, err
	}
	if reused > 0 {
		return out, nil, false, apierr.Conflict("secret_reused", "该节点密钥已被使用过，请只删除设备上的 identity.json 后重试，不要删除整个状态目录")
	}

	nodeID := target.String
	if target.Valid {
		if revoked, err = revokeCredentials(ctx, tx, nodeID); err != nil {
			return out, nil, false, err
		}
		if err := tx.QueryRowContext(ctx, `SELECT name FROM nodes WHERE id = ?`, nodeID).Scan(&name); err != nil {
			return out, nil, false, err
		}
	} else {
		if name, err = freeName(ctx, tx, name); err != nil {
			return out, nil, false, err
		}
		nodeID = id.New(id.Node)
		if _, err := tx.ExecContext(ctx, `INSERT INTO nodes (id, name, role, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`, nodeID, name, role, now, now); err != nil {
			return out, nil, false, err
		}
	}
	for _, step := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE nodes SET hostname = ?, os = ?, arch = ?, agent_version = ?, last_ip = ?, updated_at = ? WHERE id = ?`,
			[]any{clip(in.Hostname, 255), clip(in.OS, 32), clip(in.Arch, 32), clip(in.AgentVersion, 64), httpapi.ClientIP(ctx), now, nodeID}},
		{`INSERT INTO node_credentials (id, node_id, secret_hash, status, created_at, activated_at) VALUES (?, ?, ?, 'active', ?, ?)`,
			[]any{id.New(id.Credential), nodeID, hash, now, now}},
		{`UPDATE enrollments SET used_at = ?, used_secret_hash = ?, used_node_id = ? WHERE id = ?`,
			[]any{now, hash, nodeID, enrollID}},
	} {
		if _, err := tx.ExecContext(ctx, step.sql, step.args...); err != nil {
			return out, nil, false, err
		}
	}
	err = m.Audit.Record(ctx, tx, auth.AuditEntry{Actor: "agent", Action: "node.enroll", TargetType: "node", TargetID: nodeID,
		Detail: map[string]any{"name": name, "enrollment_id": enrollID, "re_enroll": target.Valid}})
	return protocol.EnrollResponse{NodeID: nodeID, NodeName: name}, revoked, true, err
}

// freeName 在名称已被占用时加序号。注册码创建后可能又有同名节点接入，不应因此让设备接入失败。
func freeName(ctx context.Context, tx *sql.Tx, name string) (string, error) {
	candidate := name
	for n := 2; ; n++ {
		taken, err := nameTaken(ctx, tx, candidate, "")
		if err != nil || !taken {
			return candidate, err
		}
		suffix := fmt.Sprintf("-%d", n)
		runes := []rune(name)
		candidate = string(runes[:min(len(runes), maxNameLen-utf8.RuneCountInString(suffix))]) + suffix
	}
}
