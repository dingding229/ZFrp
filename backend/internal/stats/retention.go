package stats

import (
	"context"
	"database/sql"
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
	return m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM traffic_hourly WHERE bucket_at<?`, store.Millis(hourCutoff(now, cfg.HourlyStatsDays))); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM traffic_daily WHERE day<?`, dayCutoff(now, loc, cfg.DailyStatsDays)); err != nil {
			return err
		}
		// Never discard active baselines or stream history based on time. Only
		// absent proxies older than any retention window can lose their metadata.
		_, err := tx.ExecContext(ctx, `DELETE FROM traffic_cursors WHERE present=0 AND received_at<?`, store.Millis(now.UTC().AddDate(0, 0, -max(cfg.HourlyStatsDays, cfg.DailyStatsDays))))
		return err
	})
}

func (m *Module) Run(ctx context.Context) error {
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
