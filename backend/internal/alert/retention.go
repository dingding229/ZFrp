package alert

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/store"
)

func (m *Module) maintain(ctx context.Context, now time.Time) error {
	at := store.Millis(now)
	if _, err := m.DB.ExecContext(ctx, `DELETE FROM alert_login_buckets WHERE at_ms<=? OR at_ms>?`, at-(10*time.Minute).Milliseconds(), at); err != nil {
		return err
	}
	return nil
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
		res, err := m.DB.ExecContext(ctx, `DELETE FROM alert_events WHERE id IN (SELECT e.id FROM alert_events e LEFT JOIN alert_rules r ON e.rule_id=r.id WHERE e.status='resolved' AND e.resolved_at<? AND NOT EXISTS(SELECT 1 FROM alert_deliveries d WHERE d.event_id=e.id AND d.status='pending') AND NOT (COALESCE(r.enabled,0)=1 AND e.fired_at>=COALESCE(NULLIF(r.enabled_at,0),r.created_at) AND e.fired_at<=? AND ?-e.fired_at<r.cooldown_seconds*1000) ORDER BY e.resolved_at,e.id LIMIT 200)`, cutoff, at, at)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n < 200 {
			break
		}
	}
	pendingCutoff := store.Millis(now.UTC().AddDate(0, 0, -max(2, min(7, settings.EventRetentionDays))))
	if err := m.advanceExpiring(ctx, at, pendingCutoff); err != nil {
		return err
	}
	return m.expirePending(ctx, at, pendingCutoff)
}

// A last chance for a receiver that silently refuses digests, and for
// individual retries whose backoff would jump past the retention deadline.
func (m *Module) advanceExpiring(ctx context.Context, at, cutoff int64) error {
	window := maxRefusalBackoff.Milliseconds()
	_, err := m.DB.ExecContext(ctx, `WITH near AS MATERIALIZED(
    SELECT id,batch_id,is_digest,force_single,next_attempt_at>=created_at+:retention AS late
    FROM alert_deliveries WHERE status='pending' AND created_at>=:cutoff AND created_at<:cutoff+:window
      AND (lease_until IS NULL OR lease_until<=:now)
 ), split AS MATERIALIZED(SELECT id FROM near WHERE force_single=0 AND (is_digest=1 OR batch_id IS NULL)),
    urgent AS MATERIALIZED(SELECT id FROM near WHERE late UNION
      SELECT d.id FROM alert_deliveries d JOIN near n ON d.batch_id=n.batch_id WHERE n.late AND n.is_digest=0)
 UPDATE alert_deliveries SET
    force_single=CASE WHEN id IN split THEN 1 ELSE force_single END,
    batch_id=CASE WHEN id IN split THEN NULL ELSE batch_id END,
    is_digest=CASE WHEN id IN split THEN 0 ELSE is_digest END,
    next_attempt_at=CASE WHEN id IN urgent THEN min(next_attempt_at,:now) ELSE next_attempt_at END
 WHERE status='pending' AND (lease_until IS NULL OR lease_until<=:now) AND (id IN split OR id IN urgent)`,
		sql.Named("now", at), sql.Named("cutoff", cutoff), sql.Named("retention", at-cutoff), sql.Named("window", window))
	return err
}

func (m *Module) expirePending(ctx context.Context, at, cutoff int64) error {
	const reason = "待发通知已超过事件保留期限"
	totals := make(map[string]int)
	for range 20 {
		n := 0
		err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
			rows, err := tx.QueryContext(ctx, `UPDATE alert_deliveries SET status='failed',last_error=?,next_attempt_at=NULL,lease_id=NULL,lease_until=NULL
       WHERE id IN (SELECT id FROM alert_deliveries WHERE status='pending' AND created_at<? AND (lease_until IS NULL OR lease_until<=?) ORDER BY created_at,id LIMIT 200)
       RETURNING channel_id`, reason, cutoff, at)
			if err != nil {
				return err
			}
			defer rows.Close()
			counts := map[string]int{}
			for rows.Next() {
				var key sql.NullString
				if err := rows.Scan(&key); err != nil {
					return err
				}
				if key.Valid {
					counts[key.String]++
				}
				n++
			}
			if err := rows.Err(); err != nil {
				return err
			}
			if err := rows.Close(); err != nil {
				return err
			}
			for key, count := range counts {
				totals[key] += count
				if _, err := tx.ExecContext(ctx, `UPDATE alert_channels SET last_error=?,last_error_at=?,error_sticky=1 WHERE id=?`, fmt.Sprintf("%s，本次作废 %d 条", reason, totals[key]), at, key); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		if n < 200 {
			break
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
	_, err := q.ExecContext(ctx, `UPDATE alert_channels SET pause_until=NULL,pause_started_at=NULL,probe_until=NULL,probe_started_at=NULL,config_blocked=0,last_error='',last_error_at=NULL,error_sticky=0,fresh_until=NULL,split_until=NULL`)
	return err
}
