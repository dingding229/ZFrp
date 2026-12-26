package backup

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/store"
)

// Outcome is the panel's latest durable backup operation result. Status is
// succeeded or failed; Sequence is independent of clock changes. Files
// rediscovered during registration are not new backup operations.
type Outcome struct {
	ID, Status string
	FinishedAt time.Time
	Sequence   int64
}

// LatestOutcome returns (nil, nil) when there is no completed operation. It
// reads the DB even when the artifact directory is temporarily unavailable.
func (m *Module) LatestOutcome(ctx context.Context) (*Outcome, error) {
	return readOutcome(ctx, m.DB)
}

func readOutcome(ctx context.Context, q store.Querier) (*Outcome, error) {
	var r Outcome
	var done int64
	err := q.QueryRowContext(ctx, `SELECT backup_id,status,finished_at,sequence FROM backup_last_outcome WHERE slot=1`).Scan(&r.ID, &r.Status, &done, &r.Sequence)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.FinishedAt = store.FromMillis(done)
	return &r, nil
}

func recordOutcome(ctx context.Context, q store.Querier, id, status string, at time.Time) error {
	_, err := q.ExecContext(ctx, `INSERT INTO backup_last_outcome (slot,backup_id,status,finished_at,sequence) VALUES (1,?,?,?,1) ON CONFLICT(slot) DO UPDATE SET backup_id=excluded.backup_id,status=excluded.status,finished_at=excluded.finished_at,sequence=backup_last_outcome.sequence+1`, id, status, store.Millis(at))
	return err
}
