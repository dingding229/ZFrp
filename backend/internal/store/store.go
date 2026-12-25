// Package store 打开 SQLite、执行迁移，并提供事务辅助。各模块自行编写访问自己数据表的 SQL。
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"time"

	_ "modernc.org/sqlite" // 纯 Go 驱动，无需 CGO
)

// DB 包装 *sql.DB。
type DB struct{ *sql.DB }

// Querier 由 *sql.DB 与 *sql.Tx 共同实现，仓储函数接收它即可参与外部事务。
type Querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Open 打开数据库并设置连接参数，不执行迁移。
func Open(ctx context.Context, path string) (*DB, error) {
	q := url.Values{
		"_pragma": {"busy_timeout(5000)", "journal_mode(WAL)", "synchronous(NORMAL)", "foreign_keys(1)"},
		"_txlock": {"immediate"}, // 事务一开始就取写锁，避免读转写时死锁
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Opaque: url.PathEscape(path), RawQuery: q.Encode()}).String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("打开数据库: %w", err)
	}
	return &DB{db}, nil
}

// Tx 在事务中执行 fn，出错自动回滚。
func (db *DB) Tx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return errors.Join(err, ignoreDone(tx.Rollback()))
	}
	return tx.Commit()
}

func ignoreDone(err error) error {
	if errors.Is(err, sql.ErrTxDone) {
		return nil
	}
	return err
}

// Millis 与 FromMillis 在 time.Time 和数据库整数之间转换。
func Millis(t time.Time) int64      { return t.UnixMilli() }
func FromMillis(ms int64) time.Time { return time.UnixMilli(ms).UTC() }
