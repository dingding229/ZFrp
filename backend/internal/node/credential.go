package node

import (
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
	now := store.Millis(time.Now())
	return m.DB.Tx(ctx, func(tx *sql.Tx) error {
		var status string
		err := tx.QueryRowContext(ctx, `SELECT status FROM node_credentials WHERE id = ? AND node_id = ?`, p.CredentialID, p.NodeID).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) || err == nil && status == "revoked" {
			return errCredentialRevoked
		}
		if err != nil {
			return err
		}
		if status == "pending" {
			if _, err := tx.ExecContext(ctx, `UPDATE node_credentials SET status = 'revoked', revoked_at = ? WHERE node_id = ? AND status = 'active'`, now, p.NodeID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE node_credentials SET status = 'active', activated_at = ? WHERE id = ?`, now, p.CredentialID); err != nil {
				return err
			}
			// 直到新凭证真正可用，更换命令才算完成；此前每次重连都会重发，避免确认丢失后停在半途。
			if _, err := tx.ExecContext(ctx, `UPDATE node_commands SET status = 'succeeded', finished_at = ? WHERE node_id = ? AND type = ? AND status IN ('pending', 'sent')`,
				now, p.NodeID, protocol.TypeCredentialRotate); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE node_credentials SET last_used_at = ? WHERE id = ?`, now, p.CredentialID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE nodes SET hostname = ?, os = ?, arch = ?, agent_version = ?, protocol_version = ?, capabilities = ?,
			last_ip = ?, last_seen_at = ?, updated_at = ? WHERE id = ?`,
			clip(h.Hostname, 255), clip(h.OS, 32), clip(h.Arch, 32), clip(h.AgentVersion, 64), version, caps, ip, now, now, p.NodeID)
		return err
	})
}

func (m *Module) credentialValid(ctx context.Context, p httpapi.Principal) (bool, error) {
	var n int
	err := m.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM node_credentials WHERE id = ? AND node_id = ? AND status = 'active'`, p.CredentialID, p.NodeID).Scan(&n)
	return n > 0, err
}

// revokeCredentials 吊销节点的全部凭证，并结束针对旧凭证的更换命令。
func revokeCredentials(ctx context.Context, tx *sql.Tx, nodeID string) (int64, error) {
	now := store.Millis(time.Now())
	res, err := tx.ExecContext(ctx, `UPDATE node_credentials SET status = 'revoked', revoked_at = ? WHERE node_id = ? AND status IN ('active', 'pending')`, now, nodeID)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE node_commands SET status = 'expired', error_code = ?, error_message = '节点凭证已被吊销', finished_at = ?
		WHERE node_id = ? AND type = ? AND status IN ('pending', 'sent')`, protocol.ErrExpired, now, nodeID, protocol.TypeCredentialRotate); err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (m *Module) handleRevoke(w http.ResponseWriter, r *http.Request) error {
	ctx, nodeID := r.Context(), r.PathValue("id")
	var revoked int64
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := m.node(ctx, tx, nodeID); err != nil {
			return err
		}
		var err error
		if revoked, err = revokeCredentials(ctx, tx, nodeID); err != nil {
			return err
		}
		return m.Audit.Record(ctx, tx, auth.AuditEntry{Actor: "admin", Action: "node.revoke_credential", TargetType: "node", TargetID: nodeID})
	})
	if err != nil {
		return err
	}
	// 提交之后再断开：此刻起新的连接一定会被拒绝。
	m.disconnect(nodeID, "", protocol.CloseCredentialRevoked, "credential revoked")
	if revoked > 0 {
		m.recordEvent(ctx, nodeID, protocol.LevelWarning, "node.credential_revoked", "节点凭证已被吊销")
	}
	m.publishNode(nodeID)
	w.WriteHeader(http.StatusNoContent)
	return nil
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
func (m *Module) storePending(ctx context.Context, nodeID string, r protocol.CredentialRotateResult) error {
	hash, err := decodeHash(r.SecretSHA256)
	if err != nil {
		return err
	}
	now := store.Millis(time.Now())
	return m.DB.Tx(ctx, func(tx *sql.Tx) error {
		var owner, status string
		err := tx.QueryRowContext(ctx, `SELECT node_id, status FROM node_credentials WHERE secret_hash = ?`, hash).Scan(&owner, &status)
		switch {
		case err == nil && owner == nodeID && status != "revoked":
			return nil
		case err == nil:
			return errInvalidHash
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE node_credentials SET status = 'revoked', revoked_at = ? WHERE node_id = ? AND status = 'pending'`, now, nodeID); err != nil {
			return err
		}
		// 等待期间凭证可能已被吊销，此时不得再发放新的。
		res, err := tx.ExecContext(ctx, `INSERT INTO node_credentials (id, node_id, secret_hash, status, created_at)
			SELECT ?, ?, ?, 'pending', ? WHERE EXISTS (SELECT 1 FROM node_credentials WHERE node_id = ? AND status = 'active')`,
			id.New(id.Credential), nodeID, hash, now, nodeID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return errCredentialRevoked
		}
		return nil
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

var errInvalidHash = errors.New("密钥哈希无效")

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
