package node

import (
	"cmp"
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
	commandTTL       = 30 * 24 * time.Hour
	upgradeTTL       = time.Hour
	restartTTL       = 10 * time.Minute // 避免节点离线很久后突然重启
	commandRetention = 7 * 24 * time.Hour
	// 给消息外层留出余量，保证整条消息不超过协议上限。
	maxPayload = protocol.MaxMessageBytes - 4<<10
)

type command struct {
	id        string
	typ       protocol.Type
	instance  string
	expiresAt time.Time
}

// instanceOf 取命令所属的实例；upgrade 的实例在 apply 中。
func instanceOf(payload []byte) (string, error) {
	var v struct {
		InstanceID string `json:"instance_id"`
		Apply      struct {
			InstanceID string `json:"instance_id"`
		} `json:"apply"`
	}
	err := json.Unmarshal(payload, &v)
	return cmp.Or(v.InstanceID, v.Apply.InstanceID), err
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
	ttl := commandTTL
	switch t {
	case protocol.TypeInstanceUpgrade:
		ttl = upgradeTTL
	case protocol.TypeInstanceControl:
		var v protocol.InstanceControl
		if err := json.Unmarshal(raw, &v); err != nil {
			return "", err
		}
		if v.Action == protocol.ActionRestart {
			ttl = restartTTL
		}
	}
	instance, err := instanceOf(raw)
	if err != nil {
		return "", err
	}
	cmdID, now := id.New(id.Command), time.Now()
	if _, err := q.ExecContext(ctx, `INSERT INTO node_commands (id, node_id, type, instance_id, payload_enc, status, created_at, expires_at) VALUES (?, ?, ?, ?, ?, 'pending', ?, ?)`,
		cmdID, nodeID, t, instance, m.Secrets.Seal(payloadContext(cmdID), raw), store.Millis(now), store.Millis(now.Add(ttl))); err != nil {
		return "", err
	}
	// 发送协程要先取得写锁，因此会等到调用方的事务结束：提交后才看得到命令，回滚则什么也不发。
	if c := m.current(nodeID); c != nil {
		c.wakeSender()
	}
	return cmdID, nil
}

const maxBatch = 32

// batch 是一次取出的命令。
type batch struct {
	send       []command
	superseded []string // 已有同一实例更新的 apply，不必再发送
	expired    []string
	more       bool // 还有可以发送的
}

// applyBarrier is shared by normal command merging and reconnect-time apply
// replacement. Any other command scoped to the instance targets its prior apply.
func (c command) applyBarrier() bool { return c.instance != "" && c.typ != protocol.TypeInstanceApply }

func (c command) expired(now time.Time) bool { return !now.Before(c.expiresAt) }

// HasLaterApplyBarrier 检查尚未结束、未过期的同实例屏障。调用方须用同一个写事务检查并决定是否替换旧 apply。
func HasLaterApplyBarrier(ctx context.Context, q store.Querier, nodeID, instanceID, applyID string) (bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT type, expires_at FROM node_commands
		WHERE node_id = ? AND instance_id = ? AND status IN ('pending', 'sent')
		AND rowid > (SELECT rowid FROM node_commands WHERE id = ?)`, nodeID, instanceID, applyID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	now := time.Now()
	for rows.Next() {
		c := command{instance: instanceID}
		var expires int64
		if err := rows.Scan(&c.typ, &expires); err != nil {
			return false, err
		}
		c.expiresAt = store.FromMillis(expires)
		if c.applyBarrier() && !c.expired(now) {
			return true, rows.Close()
		}
	}
	return false, rows.Err()
}

// takeCommands 取出本次连接尚未发送的命令，按创建顺序返回，并标记为 sent。事务只读写调度字段，不碰命令内容。
//
// 某实例的 upgrade 结束之前，其后的 apply 须等待；一旦某条命令在等待，同一实例更晚的命令也不得越过它，
// 否则 agent 会先看到较大的 seq，等待的那条随后被判为过旧。其他实例不受影响。
//
// 尚未发送的 apply 可被同一实例更新的 apply 取代，但不能跨过两者之间的 control、remove、upgrade：
// 它们针对的是排队时的配置。
func (m *Module) takeCommands(ctx context.Context, nodeID string, sent func(cmdID string) bool) (b batch, err error) {
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id, type, instance_id, expires_at FROM node_commands WHERE node_id = ? AND status IN ('pending', 'sent') ORDER BY rowid`, nodeID)
		if err != nil {
			return err
		}
		defer rows.Close()
		var open []command
		now := time.Now()
		replaceable := map[string]string{} // 实例 → 最近一条 apply，其后还没有其他命令
		superseded := map[string]bool{}
		for rows.Next() {
			var c command
			var expires int64
			if err := rows.Scan(&c.id, &c.typ, &c.instance, &expires); err != nil {
				return err
			}
			c.expiresAt = store.FromMillis(expires)
			if c.expired(now) { // 不会再发送，也就不再是屏障
				b.expired = append(b.expired, c.id)
				continue
			}
			open = append(open, c)
			switch {
			case c.instance == "":
			case c.applyBarrier():
				delete(replaceable, c.instance)
			default:
				if prev, ok := replaceable[c.instance]; ok {
					superseded[prev] = true
				}
				replaceable[c.instance] = c.id
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		upgrading, blocked := map[string]bool{}, map[string]bool{}
		for _, c := range open {
			switch {
			case sent(c.id):
				upgrading[c.instance] = upgrading[c.instance] || c.typ == protocol.TypeInstanceUpgrade
				continue
			case superseded[c.id]:
				b.superseded = append(b.superseded, c.id)
				continue
			case c.instance != "" && (blocked[c.instance] || upgrading[c.instance]):
				blocked[c.instance] = true
				continue
			case len(b.send) == maxBatch:
				b.more = true
				return nil
			}
			upgrading[c.instance] = upgrading[c.instance] || c.typ == protocol.TypeInstanceUpgrade
			if _, err := tx.ExecContext(ctx, `UPDATE node_commands SET status = 'sent', sent_at = ? WHERE id = ?`, store.Millis(now), c.id); err != nil {
				return err
			}
			b.send = append(b.send, c)
		}
		return nil
	})
	return b, err
}

// loadPayload 在发送前读取加密的内容；命令已结束时返回 nil。
func (m *Module) loadPayload(ctx context.Context, cmdID string) ([]byte, error) {
	var sealed []byte
	err := m.DB.QueryRowContext(ctx, `SELECT payload_enc FROM node_commands WHERE id = ? AND status IN ('pending', 'sent')`, cmdID).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return sealed, err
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

// openCommand 与 Module.openCommand 相同，但凭证已失效的连接视为没有这条命令。
func (c *conn) openCommand(cmdID string) (protocol.Type, error) {
	if ok, err := credentialActive(c.ctx, c.m.DB, c.principal.CredentialID); err != nil || !ok {
		return "", err
	}
	return c.m.openCommand(c.ctx, c.principal.NodeID, cmdID)
}

// acceptResult 用 agent 的结果结束命令。同时要求来源凭证仍有效：处理期间节点被吊销或重新接入时，
// 命令保持未结束，由新的连接重发结果。
func (m *Module) acceptResult(ctx context.Context, credentialID, cmdID, status string, e *protocol.Error) error {
	return m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if ok, err := credentialActive(ctx, tx, credentialID); err != nil || !ok {
			return err
		}
		return finishCommand(ctx, tx, cmdID, status, e)
	})
}

// HandleUpgradeResult 在启动时注册唯一的升级事务处理器。
func (m *Module) HandleUpgradeResult(h UpgradeResultHandler) { m.upgradeResult = h }

func (m *Module) finishUpgrade(ctx context.Context, nodeID, credentialID, status string, e protocol.Envelope) error {
	var notify func()
	if err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if credentialID != "" {
			if ok, err := credentialActive(ctx, tx, credentialID); err != nil || !ok {
				return err
			}
		}
		var expires int64
		err := tx.QueryRowContext(ctx, `SELECT expires_at FROM node_commands
			WHERE id=? AND node_id=? AND type=? AND status IN ('pending','sent')`, e.ReplyTo, nodeID, protocol.TypeInstanceUpgrade).Scan(&expires)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if credentialID != "" && expires <= store.Millis(time.Now()) {
			status, e.Error, e.Payload = "expired", &expiredError, nil
		}
		if err := finishCommand(ctx, tx, e.ReplyTo, status, e.Error); err != nil {
			return err
		}
		notify, err = m.upgradeResult(ctx, tx, nodeID, e)
		return err
	}); err != nil {
		return err
	}
	if notify != nil {
		notify()
	}
	return nil
}

func finishCommand(ctx context.Context, q store.Querier, cmdID, status string, e *protocol.Error) error {
	if e == nil {
		e = &protocol.Error{}
	}
	_, err := q.ExecContext(ctx, `UPDATE node_commands SET status = ?, error_code = ?, error_message = ?, finished_at = ? WHERE id = ? AND status IN ('pending', 'sent')`,
		status, clip(string(e.Code), 64), clip(e.Message, 2000), store.Millis(time.Now()), cmdID)
	return err
}

// closeCommand 结束一条没有得到 agent 结果的命令，并以同样的方式通知处理函数。
func (m *Module) closeCommand(ctx context.Context, nodeID, cmdID, status string, e protocol.Error) error {
	unlock, err := m.lockNode(ctx, nodeID)
	if err != nil {
		return err
	}
	defer unlock()
	t, err := m.openCommand(ctx, nodeID, cmdID)
	if err != nil || t == "" {
		return err
	}
	if t == protocol.TypeCredentialRotate {
		return m.failRotate(ctx, nodeID, cmdID, status, e)
	}
	r, err := protocol.NewEnvelope(id.New("res"), protocol.TypeResult, cmdID, nil)
	if err != nil {
		return err
	}
	r.Error = &e
	handlerCtx, stop := m.handlerContext(ctx, nodeID, "synthetic_result")
	defer stop()
	if t == protocol.TypeInstanceUpgrade && m.upgradeResult != nil {
		if err := m.finishUpgrade(handlerCtx, nodeID, "", status, r); err != nil {
			return err
		}
	} else {
		if _, err := m.invoke(handlerCtx, nodeID, r); err != nil {
			return err
		}
		if err := finishCommand(ctx, m.DB, cmdID, status, &e); err != nil {
			return err
		}
	}
	if c := m.current(nodeID); c != nil {
		c.wakeSender() // 可能有 apply 在等待这条 upgrade 结束
	}
	return nil
}

// expiredError 如实说明：过期只表示没有收到结果，不代表没有执行过。
var expiredError = protocol.Error{Code: protocol.ErrExpired, Message: "命令已过期，有效期内没有收到执行结果"}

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
		err = errors.Join(err, m.closeCommand(ctx, c[1], c[0], "expired", expiredError))
	}
	return err
}
