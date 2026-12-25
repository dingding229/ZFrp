package alert

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/id"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const maxDeliveryAttempts = 5
const deliveryLease = 30 * time.Second

func enqueue(ctx context.Context, q store.Querier, ruleID, eventID, kind string, at int64) error {
	var rows *sql.Rows
	var err error
	if kind == "firing" {
		rows, err = q.QueryContext(ctx, `SELECT c.id,c.name FROM alert_rule_channels rc JOIN alert_channels c ON c.id=rc.channel_id WHERE rc.rule_id=? AND c.enabled=1`, ruleID)
	} else {
		rows, err = q.QueryContext(ctx, `SELECT c.id,c.name FROM alert_deliveries d JOIN alert_channels c ON c.id=d.channel_id WHERE d.event_id=? AND d.kind='firing' AND c.enabled=1`, eventID)
	}
	if err != nil {
		return err
	}
	defer rows.Close()
	var routes [][2]string
	for rows.Next() {
		var pair [2]string
		if err := rows.Scan(&pair[0], &pair[1]); err != nil {
			return err
		}
		routes = append(routes, pair)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, p := range routes {
		if _, err := q.ExecContext(ctx, `INSERT INTO alert_deliveries(id,event_id,channel_id,channel_name,kind,status,next_attempt_at,created_at) VALUES(?,?,?,?,?,'pending',?,?) ON CONFLICT DO NOTHING`, id.New(id.Delivery), eventID, p[0], p[1], kind, at, at); err != nil {
			return err
		}
	}
	return nil
}

type job struct {
	key, channel, lease string
	payload             notification
	attempts            int
}

func (m *Module) claim(ctx context.Context, now time.Time) (job, error) {
	var j job
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		at := store.Millis(now)
		if _, err := tx.ExecContext(ctx, `UPDATE alert_deliveries SET status='failed',last_error='发送结果未确认或已达到重试上限',next_attempt_at=NULL,lease_until=NULL,lease_id=NULL WHERE status='pending' AND attempts>=? AND lease_until<=?`, maxDeliveryAttempts, at); err != nil {
			return err
		}
		err := tx.QueryRowContext(ctx, `SELECT d.id,COALESCE(d.channel_id,''),d.kind,d.attempts,e.rule_type,e.target_type,e.target_id,e.message
 FROM alert_deliveries d JOIN alert_events e ON e.id=d.event_id
 WHERE d.status='pending' AND d.next_attempt_at<=? AND (d.lease_until IS NULL OR d.lease_until<=?) AND d.attempts<?
 AND NOT EXISTS(SELECT 1 FROM alert_deliveries b WHERE b.channel_id=d.channel_id AND b.status='pending' AND b.lease_until>?)
 AND (d.kind='firing' OR NOT EXISTS(SELECT 1 FROM alert_deliveries f WHERE f.event_id=d.event_id AND f.channel_id=d.channel_id AND f.kind='firing' AND f.status='pending'))
 ORDER BY d.next_attempt_at,d.created_at,d.id LIMIT 1`, at, at, maxDeliveryAttempts, at).Scan(&j.key, &j.channel, &j.payload.Kind, &j.attempts, &j.payload.RuleType, &j.payload.TargetType, &j.payload.TargetID, &j.payload.Message)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		j.payload.ID = j.key
		j.attempts++
		j.lease = id.New(id.Delivery)
		if j.payload.Kind == "resolved" {
			j.payload.Message = "已恢复：" + j.payload.Message
		}
		_, err = tx.ExecContext(ctx, `UPDATE alert_deliveries SET attempts=?,lease_id=?,lease_until=? WHERE id=?`, j.attempts, j.lease, store.Millis(now.Add(deliveryLease)), j.key)
		return err
	})
	return j, err
}
func retryAfter(attempt int) time.Duration { return time.Duration(1<<(attempt-1)) * 5 * time.Second }
func (m *Module) finish(ctx context.Context, j job, now time.Time, reason string, terminal bool) error {
	status := "sent"
	var next, sent any
	sent = store.Millis(now)
	if reason != "" {
		sent = nil
		if terminal || j.attempts >= maxDeliveryAttempts {
			status = "failed"
		} else {
			status = "pending"
			next = store.Millis(now.Add(retryAfter(j.attempts)))
		}
	}
	_, err := m.DB.ExecContext(ctx, `UPDATE alert_deliveries SET status=?,next_attempt_at=?,sent_at=?,last_error=?,lease_until=NULL,lease_id=NULL WHERE id=? AND status='pending' AND lease_id=?`, status, next, sent, reason, j.key, j.lease)
	return err
}
func (m *Module) deliver(ctx context.Context, j job) (string, bool) {
	c, err := m.getChannel(ctx, m.DB, j.channel)
	if err != nil {
		return "无法读取通知渠道，请检查渠道及面板主密钥", false
	}
	if !c.Enabled {
		return "通知渠道已停用", true
	}
	if err := m.sender.send(ctx, c, j.payload); err != nil {
		return err.Error(), false
	}
	return "", false
}
func (m *Module) sendLoop(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		j, err := m.claim(ctx, time.Now())
		if err != nil {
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
		reason, terminal := m.deliver(ctx, j)
		// Persist completion even when our runner is cancelled after the provider
		// accepted the notification. The lease fences late completions.
		write, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		err = m.finish(write, j, time.Now(), reason, terminal)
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
	if m.Orphans == nil {
		m.warn("未接入未记录实例数据源；此类实例告警不可用", instanceDown)
	}
	if _, ok := m.Stats.(trafficClock); !ok {
		m.warn("未接入流量统计时区；流量告警不可用", trafficThreshold)
	}
	if m.Upgrades == nil {
		m.warn("未接入升级状态查询；升级告警不可用", upgradeFailed)
	}
	if m.Backups == nil {
		m.warn("未接入备份状态查询；备份告警不可用", backupFailed)
	}
	if m.Bus == nil {
		m.warn("未接入事件总线；登录失败和配置下发告警不可用", "")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var ch <-chan events.Event
	var subscription *events.Subscription
	if m.Bus != nil {
		subscription = m.Bus.Subscribe(1024)
		defer subscription.Close()
		ch = subscription.C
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
				case events.InstanceChanged, events.TunnelChanged, events.TrafficUpdated, events.NodeEvent, events.UpgradeChanged, events.BackupChanged:
				case events.LoginFailed, events.RevisionChanged, events.NodeChanged:
					if err := m.recordSignal(ctx, e, time.Now()); err != nil {
						m.warn("无法保存告警信号", "")
						continue
					}
				default:
					continue
				}
				m.wakeRules()
			}
		}
	})
	defer func() { cancel(); workers.Wait() }()
	tick := time.NewTicker(reconcileInterval)
	defer tick.Stop()
	m.wakeRules()
	var dropped int64
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			now := time.Now()
			if subscription != nil && subscription.Dropped() != dropped {
				dropped = subscription.Dropped()
				m.warn("部分进程内告警信号未送达；持续状态将重新读取", "")
			}
			if _, err := m.DB.ExecContext(ctx, `DELETE FROM alert_login_buckets WHERE at_ms<=?`, store.Millis(now.Add(-10*time.Minute))); err != nil {
				m.warn("无法维护登录失败计数", "")
			}
			if _, err := m.DB.ExecContext(ctx, `DELETE FROM alert_signals WHERE bad=0 AND observed_at<?`, store.Millis(now.Add(-8*24*time.Hour))); err != nil {
				m.warn("无法维护告警信号", "")
			}
		case <-m.ruleWake:
		}
		if err := m.reconcile(ctx, time.Now()); err != nil && ctx.Err() == nil {
			m.warn("无法更新告警状态", "")
		}
	}
}
