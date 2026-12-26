package store

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

//go:embed migrations/*.sql
var embedded embed.FS

type migration struct {
	version  int
	name     string
	sql      string
	checksum string
}

// Migrate 执行所有尚未执行的迁移，可重复调用。返回本次执行的数量。
//
// 编号按任务分段（见 docs/plan.md），后合并的分支可能带来较小编号，因此判断依据是
// “是否执行过”，而不是“是否大于当前最大编号”。
func (db *DB) Migrate(ctx context.Context) (int, error) {
	sub, err := fs.Sub(embedded, "migrations")
	if err != nil {
		return 0, err
	}
	return db.migrateFS(ctx, sub)
}

func (db *DB) migrateFS(ctx context.Context, fsys fs.FS) (int, error) {
	all, err := loadMigrations(fsys)
	if err != nil {
		return 0, err
	}
	for n := 0; ; n++ {
		done, err := db.migrateNext(ctx, all)
		if err != nil || done {
			return n, err
		}
	}
}

// NeedsUpgrade 判断这是否是一个已有数据、且还有迁移要执行的数据库；全新的数据库返回 false。只读，不创建任何表。
// 迁移记录与程序不符时返回与 Migrate 相同的错误。
func (db *DB) NeedsUpgrade(ctx context.Context) (bool, error) {
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations')`).Scan(&exists); err != nil || !exists {
		return false, err
	}
	sub, err := fs.Sub(embedded, "migrations")
	if err != nil {
		return false, err
	}
	all, err := loadMigrations(sub)
	if err != nil {
		return false, err
	}
	applied, err := appliedMigrations(ctx, db)
	if err != nil {
		return false, err
	}
	next, err := nextMigration(all, applied)
	return len(applied) > 0 && next != nil, err
}

// migrateNext 在一个写事务内读取已执行记录、校验，并执行下一个迁移；没有需要执行的则 done 为真。
// 记录必须在取得写锁之后读取，否则并发启动的进程会按过期的记录重复执行。
func (db *DB) migrateNext(ctx context.Context, all []migration) (done bool, err error) {
	err = db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY, name TEXT NOT NULL, checksum TEXT NOT NULL, applied_at INTEGER NOT NULL) STRICT`); err != nil {
			return err
		}
		applied, err := appliedMigrations(ctx, tx)
		if err != nil {
			return err
		}
		m, err := nextMigration(all, applied)
		if err != nil {
			return err
		}
		if m == nil {
			done = true
			return nil
		}
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			return fmt.Errorf("执行迁移 %04d_%s: %w", m.version, m.name, err)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, name, checksum, applied_at) VALUES (?, ?, ?, ?)`,
			m.version, m.name, m.checksum, Millis(time.Now()))
		return err
	})
	return done, err
}

// nextMigration 核对已执行记录并返回编号最小的未执行迁移，没有则返回 nil。
func nextMigration(all []migration, applied map[int]string) (*migration, error) {
	var next *migration
	known := make(map[int]bool, len(all))
	for i, m := range all {
		known[m.version] = true
		sum, ok := applied[m.version]
		if ok && sum != m.checksum {
			return nil, fmt.Errorf("迁移 %04d_%s 在执行后被修改过；请新增迁移而不是修改旧文件", m.version, m.name)
		}
		if !ok && next == nil {
			next = &all[i]
		}
	}
	for v := range applied {
		if !known[v] {
			return nil, fmt.Errorf("数据库包含未知迁移 %04d，可能由更新版本的面板创建，拒绝启动", v)
		}
	}
	return next, nil
}

func appliedMigrations(ctx context.Context, q Querier) (map[int]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT version, checksum FROM schema_migrations`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int]string{}
	for rows.Next() {
		var v int
		var sum string
		if err := rows.Scan(&v, &sum); err != nil {
			return nil, err
		}
		out[v] = sum
	}
	return out, rows.Err()
}

// SchemaVersion 返回已执行的最大迁移编号。
func (db *DB) SchemaVersion(ctx context.Context) (int, error) {
	var v int
	err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&v)
	return v, err
}

func loadMigrations(fsys fs.FS) ([]migration, error) {
	files, err := fs.Glob(fsys, "*.sql")
	if err != nil {
		return nil, err
	}
	var out []migration
	seen := map[int]string{}
	for _, f := range files {
		num, name, ok := strings.Cut(strings.TrimSuffix(path.Base(f), ".sql"), "_")
		v, err := strconv.Atoi(num)
		if !ok || err != nil || len(num) != 4 || v == 0 {
			return nil, fmt.Errorf("迁移文件名无效 %q，应形如 0001_name.sql", f)
		}
		if other, dup := seen[v]; dup {
			return nil, fmt.Errorf("迁移编号重复: %s 与 %s", other, f)
		}
		seen[v] = f
		body, err := fs.ReadFile(fsys, f)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(body)
		out = append(out, migration{v, name, string(body), hex.EncodeToString(sum[:])})
	}
	slices.SortFunc(out, func(a, b migration) int { return cmp.Compare(a.version, b.version) })
	return out, nil
}
