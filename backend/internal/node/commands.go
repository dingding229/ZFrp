package node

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
	"github.com/dingding229/ZFrp/backend/internal/id"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const (
	commandTTL       = 30 * 24 * time.Hour // 离线超过这么久，命令作废
	commandRetention = 7 * 24 * time.Hour
	// 给消息外层留出余量，保证整条消息不超过协议上限。
	maxPayload = protocol.MaxMessageBytes - 4<<10
)

type command struct {
	id        string
	typ       protocol.Type
	payload   []byte
	expiresAt time.Time
}

func payloadContext(cmdID string) string { return "node_commands.payload:" + cmdID }

func (m *Module) Enqueue(ctx context.Context, q store.Querier, nodeID string, t protocol.Type, payload any) (string, error) {
	if !t.Durable() {
		return "", fmt.Errorf("命令 %s 不能持久化，应使用 Call", t)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	if len(raw) > maxPayload {
		return "", apierr.New(http.StatusUnprocessableEntity, "payload_too_large", "下发内容超过 4 MiB")
	}
	cmdID, now := id.New(id.Command), time.Now()
	if _, err := q.ExecContext(ctx, `INSERT INTO node_commands (id, node_id, type, payload_enc, status, created_at, expires_at) VALUES (?, ?, ?, ?, 'pending', ?, ?)`,
		cmdID, nodeID, t, m.Secrets.Seal(payloadContext(cmdID), raw), store.Millis(now), store.Millis(now.Add(commandTTL))); err != nil {
		return "", err
	}
	// 发送协程要先取得写锁，因此会等到调用方的事务结束：提交后才看得到命令，回滚则什么也不发。
	if c := m.current(nodeID); c != nil {
		c.wakeSender()
	}
	return cmdID, nil
}

// takeCommands 取出本次连接尚未发送的命令，按创建顺序返回，并把要发送的标记为 sent。
// superseded 是已被同一实例更新的 apply 取代、不必再发送的命令。
func (m *Module) takeCommands(ctx context.Context, nodeID string, skip func(cmdID string) bool) (send, superseded []command, err error) {
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id, type, expires_at FROM node_commands WHERE node_id = ? AND status IN ('pending', 'sent') ORDER BY rowid`, nodeID)
		if err != nil {
			return err
		}
		defer rows.Close()
		var open []command
		for rows.Next() {
			var c command
			var expires int64
			if err := rows.Scan(&c.id, &c.typ, &expires); err != nil {
				return err
			}
			c.expiresAt = store.FromMillis(expires)
			if !skip(c.id) {
				open = append(open, c)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}

		latest := map[string]string{} // 实例 → 最后一条 apply
		instances := make([]string, len(open))
		for i := range open {
			c := &open[i]
			var sealed []byte
			if err := tx.QueryRowContext(ctx, `SELECT payload_enc FROM node_commands WHERE id = ?`, c.id).Scan(&sealed); err != nil {
				return err
			}
			if c.payload, err = m.Secrets.Open(payloadContext(c.id), sealed); err != nil {
				return fmt.Errorf("命令 %s: %w", c.id, err)
			}
			if c.typ == protocol.TypeInstanceApply {
				var v struct {
					InstanceID string `json:"instance_id"`
				}
				if err := json.Unmarshal(c.payload, &v); err != nil {
					return err
				}
				instances[i] = v.InstanceID
				latest[v.InstanceID] = c.id
			}
		}
		now := time.Now()
		for i, c := range open {
			switch {
			case !now.Before(c.expiresAt): // 由 sweep 处理
			case instances[i] != "" && latest[instances[i]] != c.id:
				superseded = append(superseded, c)
			default:
				if _, err := tx.ExecContext(ctx, `UPDATE node_commands SET status = 'sent', sent_at = ? WHERE id = ?`, store.Millis(now), c.id); err != nil {
					return err
				}
				send = append(send, c)
			}
		}
		return nil
	})
	return send, superseded, err
}

// openCommand 返回节点自己的、尚未结束的命令类型；不存在、已结束或属于其他节点时返回空。
func (m *Module) openCommand(ctx context.Context, nodeID, cmdID string) (protocol.Type, error) {
	var t protocol.Type
	err := m.DB.QueryRowContext(ctx, `SELECT type FROM node_commands WHERE id = ? AND node_id = ? AND status IN ('pending', 'sent')`, cmdID, nodeID).Scan(&t)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return t, err
}

func (m *Module) finishCommand(ctx context.Context, cmdID, status string, e *protocol.Error) error {
	if e == nil {
		e = &protocol.Error{}
	}
	_, err := m.DB.ExecContext(ctx, `UPDATE node_commands SET status = ?, error_code = ?, error_message = ?, finished_at = ? WHERE id = ? AND status IN ('pending', 'sent')`,
		status, clip(string(e.Code), 64), clip(e.Message, 2000), store.Millis(time.Now()), cmdID)
	return err
}

// closeCommand 结束一条没有得到 agent 结果的命令，并以同样的方式通知处理函数。
func (m *Module) closeCommand(ctx context.Context, nodeID, cmdID, status string, e protocol.Error) error {
	unlock := m.lockNode(nodeID)
	defer unlock()
	t, err := m.openCommand(ctx, nodeID, cmdID)
	if err != nil || t == "" {
		return err
	}
	r, err := protocol.NewEnvelope(id.New("res"), protocol.TypeResult, cmdID, nil)
	if err != nil {
		return err
	}
	r.Error = &e
	if t != protocol.TypeCredentialRotate {
		if _, err := m.invoke(ctx, nodeID, r); err != nil {
			return err
		}
	}
	return m.finishCommand(ctx, cmdID, status, &e)
}

// sweep 处理过期命令并清理旧数据。
func (m *Module) sweep(ctx context.Context) {
	if err := m.expireCommands(ctx); err != nil && ctx.Err() == nil {
		m.Log.Error("处理过期命令失败", "error", err)
	}
	now := time.Now()
	clean := func(what, query string, before time.Time) {
		if _, err := m.DB.ExecContext(ctx, query, store.Millis(before)); err != nil && ctx.Err() == nil {
			m.Log.Error("清理失败", "what", what, "error", err)
		}
	}
	clean("命令", `DELETE FROM node_commands WHERE status IN ('succeeded', 'failed', 'expired') AND finished_at < ?`, now.Add(-commandRetention))
	clean("注册码", `DELETE FROM enrollments WHERE expires_at < ?`, now.AddDate(0, 0, -30))
	clean("凭证", `DELETE FROM node_credentials WHERE status = 'revoked' AND revoked_at < ?`, now.AddDate(0, 0, -90))
	if s, err := m.Settings.Get(ctx); err != nil {
		m.Log.Debug("读取设置失败，跳过事件清理", "error", err)
	} else if s.EventRetentionDays > 0 {
		clean("事件", `DELETE FROM node_events WHERE occurred_at < ?`, now.AddDate(0, 0, -s.EventRetentionDays))
	}
}

func (m *Module) expireCommands(ctx context.Context) error {
	rows, err := m.DB.QueryContext(ctx, `SELECT id, node_id FROM node_commands WHERE status IN ('pending', 'sent') AND expires_at <= ?`, store.Millis(time.Now()))
	if err != nil {
		return err
	}
	defer rows.Close()
	var expired [][2]string
	for rows.Next() {
		var c [2]string
		if err := rows.Scan(&c[0], &c[1]); err != nil {
			return err
		}
		expired = append(expired, c)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, c := range expired {
		err = errors.Join(err, m.closeCommand(ctx, c[1], c[0], "expired", protocol.Error{Code: protocol.ErrExpired, Message: "节点离线过久，命令已过期"}))
	}
	return err
}
