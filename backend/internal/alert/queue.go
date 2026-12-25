package alert

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/id"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const (
	deliveryLease   = 45 * time.Second
	deliveryHorizon = 24 * time.Hour
	batchWindow     = 5 * time.Second
	maxBatch        = 20
)

func enqueue(ctx context.Context, q store.Querier, ruleID, eventID, kind string, at int64) error {
	if kind == "resolved" {
		if _, err := q.ExecContext(ctx, `UPDATE alert_deliveries SET status='failed',last_error='告警在送达前恢复，将合并发送',next_attempt_at=NULL,lease_id=NULL,lease_until=NULL WHERE event_id=? AND kind='firing' AND status='pending' AND (lease_until IS NULL OR lease_until<=? OR lease_until>?)`, eventID, at, at+deliveryLease.Milliseconds()); err != nil {
			return err
		}
	}
	var due = at
	if kind == "firing" {
		var typ string
		if err := q.QueryRowContext(ctx, `SELECT rule_type FROM alert_events WHERE id=?`, eventID).Scan(&typ); err != nil {
			return err
		}
		if typ == nodeOffline {
			due += batchWindow.Milliseconds()
		}
		_, err := q.ExecContext(ctx, `INSERT INTO alert_deliveries(id,event_id,channel_id,channel_name,kind,status,next_attempt_at,created_at) SELECT 'dlv_'||lower(hex(randomblob(16))),?,c.id,c.name,'firing','pending',?,? FROM alert_rule_channels rc JOIN alert_channels c ON c.id=rc.channel_id WHERE rc.rule_id=? AND c.enabled=1 ON CONFLICT DO NOTHING`, eventID, due, at, ruleID)
		return err
	}
	_, err := q.ExecContext(ctx, `INSERT INTO alert_deliveries(id,event_id,channel_id,channel_name,kind,status,next_attempt_at,created_at) SELECT 'dlv_'||lower(hex(randomblob(16))),?,c.id,c.name,'resolved','pending',?,? FROM alert_deliveries d JOIN alert_channels c ON c.id=d.channel_id WHERE d.event_id=? AND d.kind='firing' AND c.enabled=1 ON CONFLICT DO NOTHING`, eventID, due, at, eventID)
	return err
}
func cancelUnsent(ctx context.Context, q store.Querier, key, reason string) error {
	_, err := q.ExecContext(ctx, `UPDATE alert_deliveries SET status='failed',last_error=?,next_attempt_at=NULL,lease_id=NULL,lease_until=NULL WHERE event_id=? AND status='pending'`, reason, key)
	return err
}

type deliveryRow struct {
	key, eventID, channel string
	batch                 sql.NullString
	payload               notification
	attempts              int
	created               int64
}
type job struct {
	rows                []deliveryRow
	key, channel, lease string
	payload             notification
	updated             int64
	attempts            int
}

const dueFilter = `d.status='pending' AND (d.next_attempt_at<=:now OR d.next_attempt_at>:maxretry OR d.created_at>:now)
 AND d.created_at>:expired
 AND (d.lease_until IS NULL OR d.lease_until<=:now OR d.lease_until>:maxlease)
 AND (c.pause_until IS NULL OR c.pause_until<=:now OR c.pause_until>:maxpause OR c.pause_started_at>:now)
 AND NOT EXISTS(SELECT 1 FROM alert_deliveries b WHERE b.channel_id=d.channel_id AND b.status='pending' AND b.lease_until>:now AND b.lease_until<=:maxlease)
 AND (d.kind='firing' OR NOT EXISTS(SELECT 1 FROM alert_deliveries f WHERE f.event_id=d.event_id AND f.channel_id=d.channel_id AND f.kind='firing' AND f.status='pending'))`
const dueJoin = ` FROM alert_deliveries d JOIN alert_channels c ON d.channel_id=c.id JOIN alert_events e ON e.id=d.event_id WHERE `
const dueCols = `d.id,d.event_id,d.channel_id,d.batch_id,d.kind,d.attempts,d.created_at,e.rule_type,e.target_type,e.target_id,e.message,e.rule_name,e.fired_at,e.resolved_at,c.updated_at,
 (SELECT f.status FROM alert_deliveries f WHERE f.event_id=d.event_id AND f.channel_id=d.channel_id AND f.kind='firing')`

func readDue(scan func(...any) error) (deliveryRow, int64, error) {
	var d deliveryRow
	var updated, fired int64
	var resolved sql.NullInt64
	var firing sql.NullString
	var name string
	err := scan(&d.key, &d.eventID, &d.channel, &d.batch, &d.payload.Kind, &d.attempts, &d.created, &d.payload.RuleType, &d.payload.TargetType, &d.payload.TargetID, &d.payload.Message, &name, &fired, &resolved, &updated, &firing)
	if err != nil {
		return d, 0, err
	}
	d.payload.ID = d.key
	if d.payload.Kind == "resolved" {
		if d.payload.TargetType == "orphan_instance" && firing.String == "sent" {
			d.payload.Message = "未记录实例已移除或不再上报：" + d.payload.Message
		} else if firing.String == "sent" {
			d.payload.Message = "已恢复：" + d.payload.Message
		} else {
			d.payload.Message = "此前发生且未送达的告警现已恢复：" + d.payload.Message
		}
		if resolved.Valid {
			d.payload.Message += "\n恢复时间：" + store.FromMillis(resolved.Int64).Format(time.RFC3339)
		}
	}
	if name != "" {
		d.payload.Message += "\n规则：" + name
	}
	if name != "" {
		d.payload.Message += "\n触发时间：" + store.FromMillis(fired).Format(time.RFC3339)
	}
	return d, updated, nil
}
func (m *Module) claim(ctx context.Context, now time.Time) (job, error) {
	var j job
	at := store.Millis(now)
	args := []any{sql.Named("now", at), sql.Named("maxlease", at+deliveryLease.Milliseconds()), sql.Named("maxpause", at+deliveryHorizon.Milliseconds()), sql.Named("maxretry", at+(15*time.Minute).Milliseconds()), sql.Named("expired", at-deliveryHorizon.Milliseconds())}
	// Empty workers don't take the reserved writer lock; the transaction below
	// rechecks eligibility before acquiring any lease.
	var ready bool
	if err := m.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1`+dueJoin+dueFilter+`)`, args...).Scan(&ready); err != nil || !ready {
		return j, err
	}
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		d, updated, err := readDue(tx.QueryRowContext(ctx, `SELECT `+dueCols+dueJoin+dueFilter+` ORDER BY (c.last_error='') DESC,(d.attempts=0) DESC,d.next_attempt_at,d.created_at,d.id LIMIT 1`, args...).Scan)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		j = job{rows: []deliveryRow{d}, key: d.key, channel: d.channel, lease: id.New(id.Delivery), updated: updated, attempts: d.attempts}
		var batch any
		if d.payload.RuleType == nodeOffline && d.payload.Kind == "firing" {
			suffix := ` AND d.channel_id=:channel AND d.kind='firing' AND e.rule_type='node_offline' AND d.id<>:key`
			args = append(args, sql.Named("channel", d.channel), sql.Named("key", d.key))
			if d.batch.Valid {
				suffix += ` AND d.batch_id=:batch`
				args = append(args, sql.Named("batch", d.batch.String))
				batch = d.batch.String
			} else {
				suffix += ` AND d.batch_id IS NULL AND d.attempts=0 AND d.created_at BETWEEN :low AND :high`
				args = append(args, sql.Named("low", d.created-batchWindow.Milliseconds()), sql.Named("high", min(at, d.created+batchWindow.Milliseconds())))
			}
			filter := dueFilter
			if !d.batch.Valid && d.attempts == 0 {
				filter = strings.Replace(filter, "(d.next_attempt_at<=:now OR d.next_attempt_at>:maxretry OR d.created_at>:now)", "(:maxretry>=:now)", 1)
			}
			rows, err := tx.QueryContext(ctx, `SELECT `+dueCols+dueJoin+filter+suffix+` ORDER BY d.id LIMIT :batchLimit`, append(args, sql.Named("batchLimit", maxBatch-1))...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				r, _, err := readDue(rows.Scan)
				if err != nil {
					return err
				}
				j.rows = append(j.rows, r)
			}
			if err := rows.Err(); err != nil {
				return err
			}
			rows.Close()
			if batch == nil && len(j.rows) > 1 {
				batch = d.key
			}
		}
		for i := range j.rows {
			if _, err := tx.ExecContext(ctx, `UPDATE alert_deliveries SET lease_id=?,lease_until=?,batch_id=?,created_at=min(created_at,?) WHERE id=?`, j.lease, at+deliveryLease.Milliseconds(), batch, at, j.rows[i].key); err != nil {
				return err
			}
			j.rows[i].created = min(j.rows[i].created, at)
		}
		j.payload = d.payload
		if batch != nil {
			j.payload.ID = batch.(string)
		}
		if len(j.rows) > 1 {
			j.payload = batchNotification(j.payload.ID, j.rows)
		}
		return nil
	})
	return j, err
}
func batchNotification(key string, rows []deliveryRow) notification {
	var body strings.Builder
	fmt.Fprintf(&body, "设备离线摘要：%d 条告警\n", len(rows))
	for _, r := range rows[:min(10, len(rows))] {
		fmt.Fprintf(&body, "• %s\n", clipText(strings.ReplaceAll(r.payload.Message, "\n", "；"), 135))
	}
	if len(rows) > 10 {
		fmt.Fprintf(&body, "另有 %d 条，请在面板查看。", len(rows)-10)
	}
	return notification{ID: key, Kind: "firing", RuleType: nodeOffline, Message: body.String()}
}
func clipText(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
func retryAfter(attempt int) time.Duration {
	return min(15*time.Minute, time.Duration(1<<min(10, max(0, attempt-1)))*5*time.Second)
}

func (m *Module) saveChannelResult(ctx context.Context, q store.Querier, key string, version int64, result *deliveryError, now time.Time) error {
	if result != nil && (result.class == deliveryCanceled || result.class == deliveryBlocked) {
		return nil
	}
	text := ""
	blocked := false
	var pause any
	if result != nil {
		text = result.message
		blocked = result.class == deliveryConfig
		if result.class == deliveryRate {
			pause = store.Millis(now.Add(result.delay))
		}
	}
	// A stale send cannot write diagnostics to a revised configuration. Preserve
	// an active provider pause during concurrent manual health checks.
	_, err := q.ExecContext(ctx, `UPDATE alert_channels SET last_error=?,config_blocked=?,pause_until=CASE WHEN ? IS NOT NULL THEN max(CASE WHEN pause_started_at>? THEN 0 ELSE COALESCE(pause_until,0) END,?) ELSE pause_until END,pause_started_at=CASE WHEN ? IS NOT NULL THEN ? ELSE pause_started_at END WHERE id=? AND updated_at=?`, text, blocked, pause, store.Millis(now), pause, pause, store.Millis(now), key, version)
	return err
}
func (m *Module) finish(ctx context.Context, j job, now time.Time, result *deliveryError) error {
	if len(j.rows) == 0 {
		return nil
	}
	at := store.Millis(now)
	return m.DB.Tx(ctx, func(tx *sql.Tx) error {
		fenced := false
		for _, r := range j.rows {
			status, reason := "sent", ""
			attempt := r.attempts + 1
			var next, sent any = nil, at
			if result != nil {
				reason = result.message
				switch result.class {
				case deliveryPartial: // accepted recipients must not get duplicate mail
				case deliveryConfig, deliveryBlocked:
					status, sent = "failed", nil
					if result.class == deliveryBlocked {
						attempt--
					}
				case deliveryCanceled:
					status, sent, next = "pending", nil, at
					attempt--
					reason = ""
				default:
					status, sent = "pending", nil
					delay := retryAfter(attempt)
					if result.class == deliveryRate {
						attempt--
						delay = 0
					}
					next = min(at+delay.Milliseconds(), r.created+deliveryHorizon.Milliseconds())
					var resolved bool
					if r.payload.Kind == "firing" {
						if err := tx.QueryRowContext(ctx, `SELECT status='resolved' FROM alert_events WHERE id=?`, r.eventID).Scan(&resolved); err != nil && !errors.Is(err, sql.ErrNoRows) {
							return err
						}
					}
					if resolved || at-r.created >= deliveryHorizon.Milliseconds() {
						status, next = "failed", nil
					}
				}
			}
			res, err := tx.ExecContext(ctx, `UPDATE alert_deliveries SET status=?,attempts=?,next_attempt_at=?,sent_at=?,last_error=?,lease_until=NULL,lease_id=NULL WHERE id=? AND status='pending' AND lease_id=?`, status, attempt, next, sent, reason, r.key, j.lease)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			fenced = fenced || n > 0
		}
		if fenced {
			return m.saveChannelResult(ctx, tx, j.channel, j.updated, result, now)
		}
		return nil
	})
}
func (m *Module) deliver(ctx context.Context, j job) *deliveryError {
	c, err := m.getChannel(ctx, m.DB, j.channel)
	if err != nil {
		if ctx.Err() != nil {
			return failure(deliveryCanceled, "发送因停机取消")
		}
		return failure(deliveryRetry, "无法读取通知渠道，请检查渠道及面板主密钥")
	}
	if c.UpdatedAt != j.updated {
		return failure(deliveryCanceled, "通知渠道刚被更新")
	}
	if !c.Enabled {
		return failure(deliveryBlocked, "通知渠道已停用")
	}
	if c.Blocked {
		return failure(deliveryBlocked, c.LastError)
	}
	return m.sender.send(ctx, c, j.payload)
}
func (m *Module) sendLoop(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		j, err := m.claim(ctx, time.Now())
		if err != nil && ctx.Err() == nil {
			m.warn("无法领取告警发送任务", "")
		}
		if err != nil || j.key == "" {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			continue
		}
		result := m.deliver(ctx, j)
		write, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		err = m.finish(write, j, time.Now(), result)
		cancel()
		if err != nil {
			m.warn("无法保存告警发送结果", "")
		}
	}
}

func (m *Module) warn(message, typ string) {
	if m.Log != nil {
		m.Log.Warn(message, "rule_type", typ)
	}
}
func (m *Module) wakeRules() {
	select {
	case m.ruleWake <- struct{}{}:
	default:
	}
}
func (m *Module) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	m.stateMu.Lock()
	m.started = time.Now()
	m.stateMu.Unlock()
	var ch <-chan events.Event
	if m.subscription != nil {
		ch = m.subscription.C
		defer m.subscription.Close()
	}
	var workers sync.WaitGroup
	for range 4 {
		workers.Go(func() { m.sendLoop(ctx) })
	}
	workers.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case e := <-ch:
				switch e.Topic {
				case events.InstanceChanged, events.TunnelChanged, events.TrafficUpdated, events.NodeEvent, events.UpgradeChanged, events.BackupChanged, events.RevisionChanged:
				case events.LoginFailed, events.NodeChanged:
					if err := m.recordSignal(ctx, e, time.Now()); err != nil {
						m.warn("无法保存告警信号", "")
					}
				default:
					continue
				}
				m.wakeRules()
			}
		}
	})
	defer func() { cancel(); workers.Wait() }()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var dropped int64
	var lastEvaluation, lastMaintenance, lastRetention time.Time
	dirty := true
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-m.ruleWake:
			dirty = true
		case now := <-tick.C:
			if m.subscription != nil && m.subscription.Dropped() != dropped {
				dropped = m.subscription.Dropped()
				m.warn("部分进程内告警信号未送达；持续状态将重新读取", "")
			}
			if now.Sub(lastMaintenance) >= time.Second*5 {
				if err := m.maintain(ctx, time.Now()); err != nil {
					m.warn("无法维护告警队列和登录计数", "")
				}
				lastMaintenance = now
			}
			if now.Sub(lastRetention) >= time.Hour {
				if err := m.prune(ctx, now); err != nil {
					m.warn("告警历史保留策略未执行", "")
				}
				lastRetention = now
			}
			if dirty || now.Sub(lastEvaluation) >= reconcileInterval {
				if err := m.reconcile(ctx, now); err != nil && ctx.Err() == nil {
					m.warn("无法更新告警状态", "")
				}
				dirty = false
				lastEvaluation = now
			}
		}
	}
}
