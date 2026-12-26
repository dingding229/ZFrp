package backup

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/store"
)

// Restoring data must not reauthorize locally revoked device credentials or
// reuse the TOTP timestep consumed to confirm this very operation.
func preserveSecurityAndSchedule(live *store.DB, now time.Time) RestoreHook {
	return func(ctx context.Context, target store.Querier) error {
		old := schedule{}
		var step int64
		if live != nil {
			var err error
			old, _, err = getSchedule(ctx, live)
			if err != nil {
				return err
			}
			if err := live.QueryRowContext(ctx, `SELECT totp_last_step FROM admin WHERE id=1`).Scan(&step); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			rows, err := live.QueryContext(ctx, `SELECT id,secret_hash,coalesce(revoked_at,?) FROM node_credentials WHERE status='revoked'`, store.Millis(now))
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				var hash []byte
				var when int64
				if err := rows.Scan(&id, &hash, &when); err != nil {
					return err
				}
				if _, err := target.ExecContext(ctx, `UPDATE node_credentials SET status='revoked',revoked_at=max(coalesce(revoked_at,0),?) WHERE id=? OR secret_hash=?`, when, id, hash); err != nil {
					return err
				}
			}
			if err := rows.Err(); err != nil {
				return err
			}
		}
		if _, err := target.ExecContext(ctx, `UPDATE admin SET totp_last_step=max(totp_last_step,?,?) WHERE id=1 AND totp_enabled=1`, step, now.Unix()/30+1); err != nil {
			return err
		}
		if old.KeepCount > 0 {
			_, err := target.ExecContext(ctx, `INSERT INTO backup_schedule (id,enabled,time_of_day,interval_days,keep_count,last_run_at,updated_at) VALUES (1,0,'02:00',1,?,?,?) ON CONFLICT(id) DO UPDATE SET keep_count=max(keep_count,excluded.keep_count),last_run_at=excluded.last_run_at`, old.KeepCount, store.Millis(now), store.Millis(now))
			return err
		}
		_, err := target.ExecContext(ctx, `UPDATE backup_schedule SET last_run_at=? WHERE id=1`, store.Millis(now))
		return err
	}
}
