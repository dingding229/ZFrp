package stats

import (
	"context"
	"database/sql"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/settings"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

// Location returns the timezone currently used to build traffic day buckets.
// Read settings on each call so changes apply without restarting the panel.
func (m *Module) Location(ctx context.Context) (*time.Location, error) {
	loc, _, err := m.policy(ctx)
	return loc, err
}

func (m *Module) policy(ctx context.Context) (*time.Location, settings.Settings, error) {
	if m.Settings == nil {
		return nil, settings.Settings{}, apierr.NotImplemented("stats.settings")
	}
	cfg, err := m.Settings.Get(ctx)
	if err != nil {
		return nil, cfg, err
	}
	loc, err := time.LoadLocation(cfg.Timezone)
	if err != nil {
		return nil, cfg, err
	}
	cfg.HourlyStatsDays = max(1, min(cfg.HourlyStatsDays, 365))
	cfg.DailyStatsDays = max(1, min(cfg.DailyStatsDays, 3650))
	return loc, cfg, nil
}

func hourCutoff(now time.Time, days int) time.Time {
	return hour(now.UTC().Add(-time.Duration(days) * 24 * time.Hour))
}
func dayCutoff(now time.Time, loc *time.Location, days int) string {
	label, _ := time.Parse(time.DateOnly, now.In(loc).Format(time.DateOnly))
	return label.AddDate(0, 0, 1-days).Format(time.DateOnly)
}

func (m *Module) prune(ctx context.Context, now time.Time) error {
	loc, cfg, err := m.policy(ctx)
	if err != nil {
		return err
	}
	// Each short transaction releases the SQLite writer so other modules can proceed.
	for _, v := range []struct {
		sql    string
		cutoff any
	}{
		{`DELETE FROM traffic_hourly WHERE (bucket_at,frps_id,tunnel_id) IN (SELECT bucket_at,frps_id,tunnel_id FROM traffic_hourly WHERE bucket_at<? ORDER BY bucket_at,frps_id,tunnel_id LIMIT ?)`, store.Millis(hourCutoff(now, cfg.HourlyStatsDays))},
		{`DELETE FROM traffic_daily WHERE (day,frps_id,tunnel_id) IN (SELECT day,frps_id,tunnel_id FROM traffic_daily WHERE day<? ORDER BY day,frps_id,tunnel_id LIMIT ?)`, dayCutoff(now, loc, cfg.DailyStatsDays)},
		{`DELETE FROM traffic_cursors WHERE (frps_id,proxy_name) IN (SELECT frps_id,proxy_name FROM traffic_cursors WHERE present=0 AND received_at<? ORDER BY received_at LIMIT ?)`, store.Millis(now.UTC().AddDate(0, 0, -max(cfg.HourlyStatsDays, cfg.DailyStatsDays)))},
	} {
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			var n int64
			err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
				res, err := tx.ExecContext(ctx, v.sql, v.cutoff, pruneBatchSize)
				if err != nil {
					return err
				}
				n, err = res.RowsAffected()
				return err
			})
			if err != nil {
				return err
			}
			if n < pruneBatchSize {
				break
			}
		}
	}
	return nil
}

const pruneBatchSize = 2000

func (m *Module) Run(ctx context.Context) error {
	if m.DB == nil {
		<-ctx.Done()
		return nil
	}
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		if err := m.prune(ctx, time.Now()); err != nil && ctx.Err() == nil && m.Log != nil {
			m.Log.Warn("清理历史流量失败", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
