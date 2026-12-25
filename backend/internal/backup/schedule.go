package backup

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const scheduleContext = "backup_schedule.passphrase:1"

type schedule struct {
	Enabled       bool       `json:"enabled"`
	TimeOfDay     string     `json:"time_of_day"`
	IntervalDays  int        `json:"interval_days"`
	KeepCount     int        `json:"keep_count"`
	HasPassphrase bool       `json:"has_passphrase"`
	LastRunAt     *time.Time `json:"last_run_at"`
}

func getSchedule(ctx context.Context, q store.Querier) (schedule, []byte, error) {
	s := schedule{TimeOfDay: "02:00", IntervalDays: 1, KeepCount: 7}
	var encrypted []byte
	var last sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT enabled,time_of_day,interval_days,keep_count,passphrase_enc,last_run_at FROM backup_schedule WHERE id=1`).Scan(&s.Enabled, &s.TimeOfDay, &s.IntervalDays, &s.KeepCount, &encrypted, &last)
	if errors.Is(err, sql.ErrNoRows) {
		return s, nil, nil
	}
	if last.Valid {
		t := store.FromMillis(last.Int64)
		s.LastRunAt = &t
	}
	s.HasPassphrase = len(encrypted) > 0
	return s, encrypted, err
}

func (m *Module) getSchedule(w http.ResponseWriter, r *http.Request) error {
	s, _, err := getSchedule(r.Context(), m.DB)
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, 200, s)
}

func (m *Module) putSchedule(w http.ResponseWriter, r *http.Request) error {
	if !m.tryLock() {
		return busy()
	}
	defer m.gate.Unlock()
	if err := m.requireNoPending(); err != nil {
		return err
	}
	var in struct {
		Enabled    *bool   `json:"enabled"`
		Time       string  `json:"time_of_day"`
		Interval   int     `json:"interval_days"`
		Keep       int     `json:"keep_count"`
		Passphrase *string `json:"passphrase"`
	}
	if err := httpapi.ReadJSON(r, &in); err != nil {
		return apierr.BadRequest("定时备份请求无效")
	}
	if _, err := time.Parse("15:04", in.Time); in.Enabled == nil || err != nil || len(in.Time) != 5 || in.Interval < 1 || in.Interval > 30 || in.Keep < 1 || in.Keep > 365 {
		return apierr.Validation(apierr.FieldError{Field: "backup_schedule", Code: "invalid_schedule", Message: "时间须为 HH:MM，间隔 1 至 30 天，保留 1 至 365 份"})
	}
	if in.Passphrase != nil && !validPassphrase(*in.Passphrase) {
		return passphraseError()
	}
	ctx := r.Context()
	var saved schedule
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		_, encrypted, err := getSchedule(ctx, tx)
		if err != nil {
			return err
		}
		if in.Passphrase != nil {
			plain := []byte(*in.Passphrase)
			encrypted = m.Secrets.Seal(scheduleContext, plain)
			clear(plain)
		}
		if *in.Enabled && len(encrypted) == 0 {
			return passphraseError()
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO backup_schedule (id,enabled,time_of_day,interval_days,keep_count,passphrase_enc,updated_at) VALUES (1,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET enabled=excluded.enabled,time_of_day=excluded.time_of_day,interval_days=excluded.interval_days,keep_count=excluded.keep_count,passphrase_enc=excluded.passphrase_enc,updated_at=excluded.updated_at`, *in.Enabled, in.Time, in.Interval, in.Keep, encrypted, store.Millis(time.Now())); err != nil {
			return err
		}
		if err := m.audit(ctx, tx, "backup.schedule.update", "", false); err != nil {
			return err
		}
		saved, _, err = getSchedule(ctx, tx)
		return err
	})
	if err != nil {
		return err
	}
	m.changed("")
	return httpapi.WriteJSON(w, 200, saved)
}

func calendarDay(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// Compare wall-clock time and civil days (not 24-hour durations). At a DST
// gap the first subsequent tick can run; a repeated hour cannot run twice.
func due(s schedule, now time.Time) bool {
	if !s.Enabled || now.Format("15:04") < s.TimeOfDay {
		return false
	}
	return s.LastRunAt == nil || !calendarDay(now).Before(calendarDay(s.LastRunAt.In(now.Location())).AddDate(0, 0, s.IntervalDays))
}

func (m *Module) tick(ctx context.Context, now time.Time) error {
	if !m.tryLock() {
		return nil
	}
	defer m.gate.Unlock()
	if err := m.requireNoPending(); err != nil {
		return nil
	}
	s, encrypted, err := getSchedule(ctx, m.DB)
	if err != nil || !s.Enabled {
		return err
	}
	setting, err := m.Settings.Get(ctx)
	if err != nil {
		return err
	}
	loc, err := time.LoadLocation(setting.Timezone)
	if err != nil {
		return err
	}
	if !due(s, now.In(loc)) {
		return nil
	}
	// Claim the civil day before the run; a crash or failure won't hammer
	// the database every minute, and interrupted records are marked on boot.
	if _, err := m.DB.ExecContext(ctx, `UPDATE backup_schedule SET last_run_at=? WHERE id=1`, store.Millis(now)); err != nil {
		return err
	}
	b, err := m.start(ctx, "scheduled", false)
	if err != nil {
		return err
	}
	passphrase, err := m.Secrets.Open(scheduleContext, encrypted)
	defer clear(passphrase)
	if err != nil || len(passphrase) == 0 {
		b.Status, b.Error, b.Finished = "failed", "无法读取定时备份口令", &now
		return errors.Join(m.saveResult(ctx, &b), errors.New(b.Error))
	}
	if err := m.finish(ctx, &b, passphrase, nil); err != nil {
		return err
	}
	rows, err := m.DB.QueryContext(ctx, `SELECT `+columns+` FROM backups WHERE trigger='scheduled' AND status='succeeded' ORDER BY created_at DESC,id DESC LIMIT -1 OFFSET ?`, s.KeepCount)
	if err != nil {
		return err
	}
	defer rows.Close()
	var expired []Backup
	for rows.Next() {
		b, err := readBackup(rows)
		if err != nil {
			return err
		}
		expired = append(expired, b)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, b := range expired {
		if err := m.remove(ctx, b, "system"); err != nil {
			return err
		}
	}
	return nil
}

func (m *Module) cleanup(ctx context.Context) error {
	if err := m.ensureDir(); err != nil {
		return err
	}
	files, err := os.ReadDir(m.Dir)
	if err != nil {
		return err
	}
	for _, file := range files {
		name := file.Name()
		if strings.HasPrefix(name, ".backup-stage-") {
			if err := os.RemoveAll(filepath.Join(m.Dir, name)); err != nil {
				return err
			}
			continue
		}
		id, matched := strings.CutSuffix(name, ".zfrpbak")
		if !matched || !validID(id) {
			continue
		}
		var status string
		err := m.DB.QueryRowContext(ctx, `SELECT status FROM backups WHERE id=? AND file_name=?`, id, name).Scan(&status)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if status != "succeeded" {
			if err := removeIfPresent(filepath.Join(m.Dir, name)); err != nil {
				return err
			}
		}
	}
	if err := syncDir(m.Dir); err != nil {
		return err
	}
	var interrupted []string
	if err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `UPDATE backups SET status='failed',error_message='面板重启中断备份',finished_at=? WHERE status='running' RETURNING id`, store.Millis(time.Now()))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			interrupted = append(interrupted, id)
		}
		return rows.Err()
	}); err != nil {
		return err
	}
	for _, id := range interrupted {
		m.finished(id, "failed")
	}
	return nil
}

// Run is started by app.Runner. This worker owns queued passphrase bytes and
// releases the operation gate even when shutdown interrupts a manual backup.
func (m *Module) Run(ctx context.Context) error {
	if err := m.cleanup(ctx); err != nil {
		return err
	}
	m.ready.Store(true)
	defer m.ready.Store(false)
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case j := <-m.jobs:
			err := m.finish(ctx, &j.record, j.passphrase, nil)
			clear(j.passphrase)
			m.gate.Unlock()
			if err != nil && m.Log != nil {
				m.Log.Warn("手动备份未完成", "id", j.record.ID)
			}
		case now := <-ticker.C:
			if err := m.tick(ctx, now); err != nil && m.Log != nil {
				m.Log.Warn("定时备份未完成")
			}
		}
	}
}
