package alert

import (
	"context"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/store"
)

func (m *Module) maintain(ctx context.Context, now time.Time) error {
	at := store.Millis(now)
	if _, err := m.DB.ExecContext(ctx, `DELETE FROM alert_login_buckets WHERE at_ms<=? OR at_ms>?`, at-(10*time.Minute).Milliseconds(), at); err != nil {
		return err
	}
	_, err := m.DB.ExecContext(ctx, `UPDATE alert_deliveries SET status='failed',last_error='发送超过 24 小时重试期限',next_attempt_at=NULL,lease_until=NULL,lease_id=NULL WHERE id IN (SELECT id FROM alert_deliveries WHERE status='pending' AND created_at<=? AND (lease_until IS NULL OR lease_until<=? OR lease_until>?) LIMIT 200)`, at-deliveryHorizon.Milliseconds(), at, at+deliveryLease.Milliseconds())
	return err
}
func (m *Module) prune(ctx context.Context, now time.Time) error {
	if m.Settings == nil {
		return errSourceMissing
	}
	settings, err := m.Settings.Get(ctx)
	if err != nil {
		return err
	}
	if settings.EventRetentionDays <= 0 {
		return nil
	}
	at, cutoff := store.Millis(now), store.Millis(now.AddDate(0, 0, -settings.EventRetentionDays))
	for range 20 { // each write lock affects at most 200 historical incidents
		res, err := m.DB.ExecContext(ctx, `DELETE FROM alert_events WHERE id IN (SELECT e.id FROM alert_events e LEFT JOIN alert_rules r ON e.rule_id=r.id WHERE e.status='resolved' AND e.resolved_at<? AND NOT EXISTS(SELECT 1 FROM alert_deliveries d WHERE d.event_id=e.id AND d.status='pending') AND NOT (COALESCE(r.enabled,0)=1 AND e.fired_at>=r.enabled_at AND e.fired_at<=? AND ?-e.fired_at<r.cooldown_seconds*1000) ORDER BY e.resolved_at,e.id LIMIT 200)`, cutoff, at, at)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n < 200 {
			return err
		}
	}
	return nil
}

// ResetAfterRestore participates in S4b's private candidate DB transaction. It
// must not touch the running database and runs before replacement is published.
func ResetAfterRestore(ctx context.Context, q store.Querier) error {
	if _, err := q.ExecContext(ctx, `UPDATE alert_deliveries SET status='failed',last_error='备份恢复后已作废旧通知',next_attempt_at=NULL,lease_id=NULL,lease_until=NULL WHERE status='pending'`); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `DELETE FROM alert_conditions`); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `DELETE FROM alert_login_buckets`); err != nil {
		return err
	}
	_, err := q.ExecContext(ctx, `UPDATE alert_channels SET pause_until=NULL,pause_started_at=NULL`)
	return err
}
