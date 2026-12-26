package node

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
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

var (
	errCredential        = apierr.New(http.StatusUnauthorized, "invalid_credential", "节点凭证无效或已被吊销")
	errCredentialRevoked = errors.New("节点凭证已被吊销")
)

// AuthenticateAgent 核对 "Bearer <node_id>.<secret>"。所有失败返回相同错误，不透露节点是否存在。
func (m *Module) AuthenticateAgent(r *http.Request) (httpapi.Principal, error) {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return httpapi.Principal{}, errCredential
	}
	nodeID, hash, err := protocol.ParseCredential(token)
	if err != nil {
		return httpapi.Principal{}, errCredential
	}
	p := httpapi.Principal{NodeID: nodeID}
	// 密钥是 256 位随机数，按哈希查找不会泄露可利用的时间差。
	err = m.DB.QueryRowContext(r.Context(), `SELECT id FROM node_credentials WHERE secret_hash = ? AND node_id = ? AND status IN ('active', 'pending')`,
		hash, nodeID).Scan(&p.CredentialID)
	if errors.Is(err, sql.ErrNoRows) {
		return httpapi.Principal{}, errCredential
	}
	return p, err
}

// admit 在握手完成时确认凭证仍有效，登记节点信息；待启用的凭证在此刻生效，旧凭证同时失效。
func (m *Module) admit(ctx context.Context, p httpapi.Principal, h protocol.Hello, version int, caps, ip string) error {
	var status string
	if err := m.DB.QueryRowContext(ctx, `SELECT status FROM node_credentials WHERE id = ?`, p.CredentialID).Scan(&status); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if status == "pending" { // 启用它会作废旧凭证，须先等旧连接的消息处理完；其他状态不会再变回 pending
		unlock, err := m.fence(ctx, p.NodeID)
		if err != nil {
			return err
		}
		defer unlock()
	}
	now, orphaned := store.Millis(time.Now()), false
	var replaced []string
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		var status string
		var rotation sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT status, rotation_id FROM node_credentials WHERE id = ? AND node_id = ?`, p.CredentialID, p.NodeID).Scan(&status, &rotation)
		if errors.Is(err, sql.ErrNoRows) || err == nil && status == "revoked" {
			return errCredentialRevoked
		}
		if err != nil {
			return err
		}
		if status == "pending" {
			// 直到新凭证真正可用，更换命令才算完成；此前每次重连都会重发，避免确认丢失后停在半途。
			res, err := tx.ExecContext(ctx, `UPDATE node_commands SET status = 'succeeded', finished_at = ?
				WHERE id = ? AND node_id = ? AND type = ? AND status IN ('pending', 'sent') AND expires_at > ?`,
				now, rotation, p.NodeID, protocol.TypeCredentialRotate, now)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 { // 更换已失败或过期：只作废这个待启用凭证并提交，旧凭证继续有效
				orphaned = true
				_, err := tx.ExecContext(ctx, `UPDATE node_credentials SET status = 'revoked', revoked_at = ? WHERE id = ?`, now, p.CredentialID)
				return err
			}
			if replaced, err = revokeWhere(ctx, tx, now, `node_id = ? AND status = 'active'`, p.NodeID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE node_credentials SET status = 'active', activated_at = ? WHERE id = ?`, now, p.CredentialID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE node_credentials SET last_used_at = ? WHERE id = ?`, now, p.CredentialID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE nodes SET hostname = ?, os = ?, arch = ?, agent_version = ?, protocol_version = ?, capabilities = ?,
			last_ip = ?, last_seen_at = ?, updated_at = ? WHERE id = ?`,
			clip(h.Hostname, 255), clip(h.OS, 32), clip(h.Arch, 32), clip(h.AgentVersion, 64), version, caps, ip, now, now, p.NodeID)
		if err == nil {
			m.cancelRevoked(p.NodeID, replaced)
		}
		return err
	})
	if err != nil {
		return err
	}
	if orphaned {
		return errCredentialRevoked
	}
	m.disconnect(p.NodeID, replaced, protocol.CloseCredentialRevoked, "credential replaced")
	return nil
}

func credentialActive(ctx context.Context, q store.Querier, credentialID string) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM node_credentials WHERE id = ? AND status = 'active'`, credentialID).Scan(&n)
	return n > 0, err
}

// revokeWhere 吊销符合条件的凭证，返回它们的 ID。
func revokeWhere(ctx context.Context, q store.Querier, now int64, where string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, `UPDATE node_credentials SET status = 'revoked', revoked_at = ? WHERE `+where+` RETURNING id`, append([]any{now}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var credentialID string
		if err := rows.Scan(&credentialID); err != nil {
			return nil, err
		}
		ids = append(ids, credentialID)
	}
	return ids, rows.Err()
}

// revokeCredentials 吊销节点的全部凭证，并结束针对旧凭证的更换命令。返回本次实际吊销的凭证 ID，提交后只断开使用它们的连接。
func revokeCredentials(ctx context.Context, tx store.Querier, nodeID string) ([]string, error) {
	now := store.Millis(time.Now())
	ids, err := revokeWhere(ctx, tx, now, `node_id = ? AND status IN ('active', 'pending')`, nodeID)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE node_commands SET status = 'expired', error_code = ?, error_message = '节点凭证已被吊销', finished_at = ?
		WHERE node_id = ? AND type = ? AND status IN ('pending', 'sent')`, protocol.ErrExpired, now, nodeID, protocol.TypeCredentialRotate); err != nil {
		return nil, err
	}
	return ids, nil
}

func (m *Module) handleRevoke(w http.ResponseWriter, r *http.Request) error {
	ctx, nodeID := r.Context(), r.PathValue("id")
	unlock, err := m.fence(ctx, nodeID)
	if err != nil {
		return err
	}
	defer unlock()
	var revoked []string
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := m.node(ctx, tx, nodeID); err != nil {
			return err
		}
		var err error
		if revoked, err = revokeCredentials(ctx, tx, nodeID); err != nil {
			return err
		}
		if err := m.Audit.Record(ctx, tx, auth.AuditEntry{Actor: "admin", Action: "node.revoke_credential", TargetType: "node", TargetID: nodeID}); err != nil {
			return err
		}
		m.cancelRevoked(nodeID, revoked)
		return nil
	})
	if err != nil {
		return err
	}
	// 业务上下文已在事务内取消；提交后发送关闭码。
	m.afterRevoke(ctx, nodeID, revoked)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (m *Module) afterRevoke(ctx context.Context, nodeID string, revoked []string) {
	m.disconnect(nodeID, revoked, protocol.CloseCredentialRevoked, "credential revoked")
	if len(revoked) > 0 {
		m.recordEvent(ctx, nodeID, protocol.LevelWarning, "node.credential_revoked", "节点凭证已被吊销")
	}
	m.publishNode(nodeID)
}

// RevokeNode 在调用方的事务中吊销节点的全部凭证，并把未结束的命令全部标为 expired：不再发送，也不交付结果。
// 提交成功后必须调用 after，断开现有连接并发布变化；回滚时不得调用。审计由调用方记录。
//
// q 必须是写事务。与其他吊销操作一样，先让连接失效并取消其 ctx；但此时已持有写锁，不能再等节点锁（见 fence），
// 改由写锁保证先后：正在处理的消息要么在本事务开始前已提交，要么要等本事务结束，那时 ctx 已取消，无法提交。
// 本事务若回滚，在线的 agent 只会重连一次。
func (m *Module) RevokeNode(ctx context.Context, q store.Querier, nodeID string) (after func(), err error) {
	if _, err := m.node(ctx, q, nodeID); err != nil {
		return nil, err
	}
	revoked, err := revokeCredentials(ctx, q, nodeID)
	if err != nil {
		return nil, err
	}
	if _, err := q.ExecContext(ctx, `UPDATE node_commands SET status = 'expired', error_code = ?, error_message = '节点已解除管理', finished_at = ?
		WHERE node_id = ? AND status IN ('pending', 'sent')`, protocol.ErrExpired, store.Millis(time.Now()), nodeID); err != nil {
		return nil, err
	}
	m.cancelRevoked(nodeID, revoked)
	return func() { m.afterRevoke(context.WithoutCancel(ctx), nodeID, revoked) }, nil
}

func (m *Module) handleRotate(w http.ResponseWriter, r *http.Request) error {
	ctx, nodeID := r.Context(), r.PathValue("id")
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := m.node(ctx, tx, nodeID); err != nil {
			return err
		}
		if !m.Online(nodeID) {
			return errOffline
		}
		var open int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM node_commands WHERE node_id = ? AND type = ? AND status IN ('pending', 'sent')`,
			nodeID, protocol.TypeCredentialRotate).Scan(&open); err != nil || open > 0 {
			return err // 已有更换在进行，不重复创建
		}
		if _, err := m.Enqueue(ctx, tx, nodeID, protocol.TypeCredentialRotate, protocol.CredentialRotate{}); err != nil {
			return err
		}
		return m.Audit.Record(ctx, tx, auth.AuditEntry{Actor: "admin", Action: "node.rotate_credential", TargetType: "node", TargetID: nodeID})
	})
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusAccepted)
	return nil
}

// storePending 保存 agent 生成的新密钥哈希。重复收到同一结果时不变。
//
// 在同一事务中确认：来源连接的凭证仍是当前凭证，且该更换命令尚未结束。处理期间节点可能已被吊销或重新接入，
// 那时旧连接的结果不得再产生任何有效凭证。
func (m *Module) storePending(ctx context.Context, p httpapi.Principal, cmdID string, r protocol.CredentialRotateResult) error {
	hash, err := decodeHash(r.SecretSHA256)
	if err != nil {
		return err
	}
	now, nodeID := store.Millis(time.Now()), p.NodeID
	return m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if ok, err := credentialActive(ctx, tx, p.CredentialID); err != nil {
			return err
		} else if !ok {
			return errStaleResult
		}
		var open int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM node_commands WHERE id = ? AND node_id = ? AND status IN ('pending', 'sent') AND expires_at > ?`, cmdID, nodeID, now).Scan(&open); err != nil {
			return err
		}
		if open == 0 {
			return errStaleResult
		}
		var pendingHash []byte
		var rotation string
		err := tx.QueryRowContext(ctx, `SELECT secret_hash, rotation_id FROM node_credentials WHERE node_id = ? AND status = 'pending'`, nodeID).Scan(&pendingHash, &rotation)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		case rotation == cmdID && bytes.Equal(pendingHash, hash):
			return nil
		case rotation == cmdID:
			return errHashChanged
		default: // 以前的更换留下的，已经没有用处
			if _, err := tx.ExecContext(ctx, `UPDATE node_credentials SET status = 'revoked', revoked_at = ? WHERE node_id = ? AND status = 'pending'`, now, nodeID); err != nil {
				return err
			}
		}
		var used int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM node_credentials WHERE secret_hash = ?`, hash).Scan(&used); err != nil {
			return err
		}
		if used > 0 {
			return errInvalidHash
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO node_credentials (id, node_id, secret_hash, status, created_at, rotation_id) VALUES (?, ?, ?, 'pending', ?, ?)`,
			id.New(id.Credential), nodeID, hash, now, cmdID)
		return err
	})
}

// failRotate 结束一次没有成功的更换，同时作废待启用的凭证，不留下没有用处的有效凭证。
func (m *Module) failRotate(ctx context.Context, nodeID, cmdID, status string, e protocol.Error) error {
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		// 新凭证可能刚好已在握手中启用，命令也随之结束，此时不得改动。
		var open int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM node_commands WHERE id = ? AND status IN ('pending', 'sent')`, cmdID).Scan(&open); err != nil || open == 0 {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE node_credentials SET status = 'revoked', revoked_at = ? WHERE node_id = ? AND status = 'pending'`,
			store.Millis(time.Now()), nodeID); err != nil {
			return err
		}
		return finishCommand(ctx, tx, cmdID, status, &e)
	})
	if err != nil {
		return err
	}
	m.recordEvent(ctx, nodeID, protocol.LevelWarning, "node.credential_rotate_failed", "更换节点凭证失败，旧凭证继续有效："+e.Message)
	return nil
}

var (
	errInvalidHash = errors.New("密钥哈希无效")
	errHashChanged = errors.New("同一次更换返回了不同的密钥哈希")
	errStaleResult = errors.New("结果来自已失效的凭证或已结束的更换")
)

func decodeHash(s string) ([]byte, error) {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 32 || s != strings.ToLower(s) {
		return nil, errInvalidHash
	}
	return b, nil
}

// clip 截断来自 agent 的文本，不切断多字节字符。
func clip(s string, n int) string {
	s = strings.ToValidUTF8(s, "")
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
