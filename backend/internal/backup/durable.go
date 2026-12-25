package backup

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"syscall"
)

// A FULL commit syncs the WAL, including earlier writes. Physical deletion
// must not precede the durable database transaction authorizing it.
func durableTx(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) (err error) {
	c, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err = c.ExecContext(ctx, `PRAGMA synchronous=FULL`); err != nil {
		return err
	}
	defer func() {
		if _, e := c.ExecContext(context.WithoutCancel(ctx), `PRAGMA synchronous=NORMAL`); e != nil {
			_ = c.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	tx, err := c.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

var (
	errBackupDir   = errors.New("backup directory is not private")
	errSpace       = errors.New("insufficient disk space")
	errTooLarge    = errors.New("database exceeds archive limit")
	errKey         = errors.New("backup key unavailable")
	errScheduleKey = errors.New("scheduled backup passphrase unavailable")
)

func failureCode(err error) string {
	var sqliteCode interface{ Code() int }
	if errors.As(err, &sqliteCode) && sqliteCode.Code()&0xff == 13 {
		return "insufficient_space"
	} // SQLITE_FULL
	switch {
	case errors.Is(err, errBackupDir):
		return "backup_directory_permissions"
	case errors.Is(err, os.ErrPermission):
		return "permission_denied"
	case errors.Is(err, errSpace), errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return "insufficient_space"
	case errors.Is(err, errTooLarge):
		return "database_too_large"
	case errors.Is(err, errScheduleKey):
		return "schedule_key_unavailable"
	case errors.Is(err, errKey):
		return "key_unavailable"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		return "interrupted"
	default:
		return "backup_io_failed"
	}
}
