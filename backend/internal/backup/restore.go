package backup

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/store"
	"github.com/dingding229/ZFrp/backend/internal/version"
)

const (
	dbName             = "zfrp.db"
	keyName            = "secret.key"
	retiredDir         = ".restore-applied"
	stagePrefix        = ".restore-stage-"
	maxCredentialBytes = 4096
	credentialWarning  = "备份后新接入或更换凭证的节点需要用新的注册码重新接入；设备上运行的实例不会被自动删除。"
	accountWarning     = "恢复会使当前会话失效。备份时的管理员旧密码及备份时仍有效的两步验证恢复码会重新生效。"
	restoreAction      = "backup.restore"
	adminPasswordField = "admin_password"
	totpCodeField      = "totp_code"
)

func syncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func removeIfPresent(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// ApplyPending runs under the exclusive data-dir lock, before key loading or
// SQLite open. The pending pair remains immutable until both names are durable.
// No other process may open either live file until this function succeeds.
func ApplyPending(dataDir string) error { return applyPending(dataDir, nil) }

// check is a test failpoint. Returning after any error leaves a replayable
// journal, never a live database that the application is allowed to open.
func applyPending(dataDir string, check func(string) error) error {
	if check == nil {
		check = func(string) error { return nil }
	}
	marker := filepath.Join(dataDir, pendingDir)
	retired := filepath.Join(dataDir, retiredDir)
	if err := os.RemoveAll(retired); err != nil {
		return err
	}
	ents, err := os.ReadDir(dataDir)
	if err != nil {
		return err
	}
	for _, ent := range ents {
		if strings.HasPrefix(ent.Name(), stagePrefix) || strings.HasPrefix(ent.Name(), ".restore-upload-") {
			if err := os.RemoveAll(filepath.Join(dataDir, ent.Name())); err != nil {
				return err
			}
		}
	}
	// Unlink scratch hard links before validation, even when no journal exists.
	for _, name := range []string{dbName, keyName} {
		if err := removeIfPresent(filepath.Join(dataDir, ".restore-install-"+name)); err != nil {
			return err
		}
	}
	st, err := os.Lstat(marker)
	if errors.Is(err, os.ErrNotExist) {
		return syncDir(dataDir)
	}
	if err != nil {
		return err
	}
	if !st.IsDir() || st.Mode().Perm()&0o077 != 0 {
		return errors.New("恢复日志目录无效")
	}
	for _, name := range []string{dbName, keyName} {
		st, err := os.Lstat(filepath.Join(marker, name))
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() || st.Mode().Perm()&0o077 != 0 || st.Size() == 0 {
			return errors.New("恢复日志文件无效")
		}
	}
	// Persist removal before replacing the main database. WAL/journal files
	// from the old database must never be opened against the restored one.
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := removeIfPresent(filepath.Join(dataDir, dbName+suffix)); err != nil {
			return err
		}
		if err := check("remove" + suffix); err != nil {
			return err
		}
	}
	if err := syncDir(dataDir); err != nil {
		return err
	}
	if err := check("sidecars-synced"); err != nil {
		return err
	}
	for _, name := range []string{dbName, keyName} {
		live := filepath.Join(dataDir, name)
		install := filepath.Join(dataDir, ".restore-install-"+name)
		if err := os.Link(filepath.Join(marker, name), install); err != nil {
			return err
		}
		if err := check("link-" + name); err != nil {
			return err
		}
		if err := os.Rename(install, live); err != nil {
			return err
		}
		// POSIX permits rename to do nothing if the names already identify
		// the same inode (replaying after a previous successful install).
		if err := removeIfPresent(install); err != nil {
			return err
		}
		if err := check("replace-" + name); err != nil {
			return err
		}
	}
	if err := syncDir(dataDir); err != nil {
		return err
	}
	if err := check("pair-synced"); err != nil {
		return err
	}
	// Do not delete staging files one by one at the journal name. A crash
	// before the rename is durable can safely replay; afterwards it can only
	// see an already-installed pair and discard the retired name.
	if err := os.Rename(marker, retired); err != nil {
		return err
	}
	if err := check("retired"); err != nil {
		return err
	}
	if err := syncDir(dataDir); err != nil {
		return err
	}
	if err := check("retirement-synced"); err != nil {
		return err
	}
	if err := os.RemoveAll(retired); err != nil {
		return err
	}
	if err := check("retired-removed"); err != nil {
		return err
	}
	return syncDir(dataDir)
}

func publishRestore(dataDir, stage string, check func(string) error) error {
	if check == nil {
		check = func(string) error { return nil }
	}
	if err := syncDir(stage); err != nil {
		return err
	}
	if err := check("stage-synced"); err != nil {
		return err
	}
	if err := os.Rename(stage, filepath.Join(dataDir, pendingDir)); err != nil {
		return err
	}
	if err := check("published"); err != nil {
		return err
	}
	if err := syncDir(dataDir); err != nil {
		return err
	}
	return check("publication-synced")
}

func writeKey(path string, key []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	var b [45]byte
	base64.StdEncoding.Encode(b[:44], key)
	b[44] = '\n'
	defer clear(b[:])
	_, err = f.Write(b[:])
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// inspect and migrate only the private candidate, then expire work that must
// never cross the restore boundary. Keep all instance sequences/revisions and
// active node credential hashes; node hello reconciliation uses device maxima.
func prepareDB(ctx context.Context, path string, live *store.DB) (*store.DB, error) {
	// Read-only immutable first pass: never attach sidecars named by the upload.
	dsn := (&url.URL{Scheme: "file", Opaque: url.PathEscape(path), RawQuery: "mode=ro&immutable=1&_pragma=trusted_schema(OFF)"}).String()
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	err = validateDB(ctx, raw)
	err = errors.Join(err, raw.Close())
	if err != nil {
		return nil, err
	}
	// Disallow untrusted functions from schema objects. DELETE makes the
	// staged file independently replayable (no auxiliary live journal needed).
	q := url.Values{"mode": {"rw"}, "_pragma": {"trusted_schema(OFF)", "journal_mode(DELETE)", "foreign_keys(ON)", "synchronous(FULL)"}, "_txlock": {"immediate"}}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Opaque: url.PathEscape(path), RawQuery: q.Encode()}).String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	candidate := &store.DB{DB: db}
	if _, err := candidate.Migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	if err := compareSchema(ctx, live, candidate); err != nil {
		db.Close()
		return nil, err
	}
	return candidate, nil
}

// A pending credential and its rotate command are one unit of recovery. Keep
// rotation_id for history, but revoke the credential in the same transaction
// that expires all in-flight commands. Preserve traffic flow history and
// cursors; only agent reconciliation is allowed to switch the current flow.
func invalidateRestoreState(ctx context.Context, db *store.DB, now int64, hooks ...RestoreHook) error {
	return db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM sessions`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE node_credentials SET status='revoked', revoked_at=? WHERE status='pending'`, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE node_commands SET status='expired', error_code='restored', error_message='', finished_at=? WHERE status IN ('pending','sent')`, now); err != nil {
			return err
		}
		for i, hook := range hooks {
			if hook == nil {
				return fmt.Errorf("恢复后处理函数 %d 未配置", i+1)
			}
			if err := hook(ctx, tx); err != nil {
				return fmt.Errorf("恢复后处理函数 %d: %w", i+1, err)
			}
		}
		stmts := []struct {
			query string
			args  []any
		}{
			{`DELETE FROM enrollments`, nil},
			{`UPDATE upgrade_job_items SET status='failed', error_code='restored', error_message='', updated_at=? WHERE status IN ('pending','downloading','verifying','switching','checking')`, []any{now}},
			{`UPDATE upgrade_jobs SET status='failed', finished_at=? WHERE status IN ('pending','running')`, []any{now}},
			{`DELETE FROM backups`, nil}, // metadata for files that did not travel in this archive
		}
		for _, s := range stmts {
			if _, err := tx.ExecContext(ctx, s.query, s.args...); err != nil {
				return err
			}
		}
		return nil
	})
}

// Migration receipts alone don't authenticate the SQL schema. Compare the
// migrated private copy with the live schema before any restore-time updates
// can run attacker-supplied triggers, or the file reaches a normal connection.
func compareSchema(ctx context.Context, live, candidate *store.DB) error {
	const query = `SELECT type,name,tbl_name,coalesce(sql,'') FROM sqlite_schema ORDER BY type,name COLLATE BINARY`
	a, err := live.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer a.Close()
	b, err := candidate.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer b.Close()
	for a.Next() {
		if !b.Next() {
			return errInvalidBackup
		}
		var x, y [4]string
		if err := a.Scan(&x[0], &x[1], &x[2], &x[3]); err != nil {
			return err
		}
		if err := b.Scan(&y[0], &y[1], &y[2], &y[3]); err != nil {
			return err
		}
		if x != y {
			return errInvalidBackup
		}
	}
	if b.Next() {
		return errInvalidBackup
	}
	return errors.Join(a.Err(), b.Err())
}

func validateDB(ctx context.Context, db *sql.DB) error {
	var result string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check(1)`).Scan(&result); err != nil || result != "ok" {
		return errInvalidBackup
	}
	var applied int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&applied); err != nil || applied == 0 {
		return errInvalidBackup
	}
	rows, err := db.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return errInvalidBackup
	}
	defer rows.Close()
	if rows.Next() {
		return errInvalidBackup
	}
	return rows.Err()
}

func (m *Module) stage(ctx context.Context, upload io.Reader, passphrase []byte) error {
	stage, err := os.MkdirTemp(m.DataDir, stagePrefix)
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	path := filepath.Join(stage, dbName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	localKey, err := secret.LoadOrCreateKey(m.KeyPath, false)
	if err != nil {
		f.Close()
		return err
	}
	defer clear(localKey)
	key, producer, err := decode(upload, f, passphrase, localKey)
	defer clear(key)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if !compatibleVersion(producer, version.Version) {
		return errInvalidBackup
	}
	if err := writeKey(filepath.Join(stage, keyName), key); err != nil {
		return err
	}
	candidate, err := prepareDB(ctx, path, m.DB)
	if err != nil {
		return errInvalidBackup
	} // don't log attacker-controlled SQLite details
	defer candidate.Close()
	if err := invalidateRestoreState(ctx, candidate, store.Millis(time.Now()), m.RestoreHooks...); err != nil {
		return err
	}

	// Seal the safety copy with the master key that will be active when
	// the restore finishes. Its encrypted payload still contains the OLD
	// master key, so restoring this local copy can also undo a key change.
	before, err := m.start(ctx, "pre_restore", false)
	if err != nil {
		return err
	}
	if err := m.finish(ctx, &before, nil, key); err != nil {
		return err
	}
	defer func() {
		// If preparation failed before publishing, the replacement key
		// won't become active. Do not leave an unusable rollback archive.
		if _, err := os.Lstat(filepath.Join(m.DataDir, pendingDir)); !os.IsNotExist(err) {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := m.DB.ExecContext(cleanup, `DELETE FROM backups WHERE id=?`, before.ID); err == nil {
			_ = removeIfPresent(filepath.Join(m.Dir, before.FileName))
			_ = syncDir(m.Dir)
			m.changed(before.ID)
		}
	}()
	if err := m.copyInventory(ctx, candidate); err != nil {
		return err
	}
	if err := m.audit(ctx, candidate, restoreAction, before.ID, false); err != nil {
		return err
	}
	if err := candidate.Close(); err != nil {
		return err
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			return errors.New("恢复数据库未完成日志清理")
		}
	}
	f, err = os.Open(path)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := m.audit(ctx, m.DB, restoreAction, before.ID, false); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return publishRestore(m.DataDir, stage, nil)
}

func (m *Module) restore(w http.ResponseWriter, r *http.Request) error {
	if m.SensitiveOperationConfirmer == nil || m.Restart == nil || len(m.RestoreHooks) == 0 {
		return apierr.NotImplemented(restoreAction)
	}
	if !m.tryLock() {
		return busy()
	}
	defer m.gate.Unlock()
	if err := m.requireNoPending(); err != nil {
		return err
	}
	if r.ContentLength > maxBackupLen {
		return uploadTooLarge()
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBackupLen)
	reader, err := r.MultipartReader()
	if err != nil {
		return apierr.BadRequest("需要 multipart/form-data")
	}
	// Stream to a private spool; ParseMultipartForm can spill to a shared temp
	// directory and buffers form fields without our field-specific limits.
	spool, err := os.CreateTemp(m.DataDir, ".restore-upload-")
	if err != nil {
		return err
	}
	defer os.Remove(spool.Name())
	defer spool.Close()
	seen := map[string]bool{}
	var passphrase, password, code []byte
	defer func() { clear(passphrase); clear(password); clear(code) }()
	for {
		p, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return multipartError(err)
		}
		name := p.FormName()
		if seen[name] {
			return apierr.BadRequest("重复的恢复表单字段")
		}
		seen[name] = true
		switch name {
		case "file":
			if _, err := io.Copy(spool, p); err != nil {
				return multipartError(err)
			}
		case "passphrase", adminPasswordField, totpCodeField:
			v, err := io.ReadAll(io.LimitReader(p, maxCredentialBytes+1))
			if err != nil {
				return multipartError(err)
			}
			if len(v) > maxCredentialBytes {
				clear(v)
				return apierr.Validation(apierr.FieldError{Field: name, Code: "invalid_length", Message: "恢复凭证过长"})
			}
			switch name {
			case "passphrase":
				passphrase = v
			case adminPasswordField:
				password = v
			case totpCodeField:
				code = v
			}
		default:
			return apierr.BadRequest("未知的恢复表单字段")
		}
	}
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		return multipartError(err)
	}
	var missing []apierr.FieldError
	if !seen["file"] {
		missing = append(missing, apierr.FieldError{Field: "file", Code: "required", Message: "请选择备份文件"})
	}
	if !seen["passphrase"] {
		missing = append(missing, apierr.FieldError{Field: "passphrase", Code: "required", Message: "请提供备份口令字段；本地安全归档留空"})
	}
	if len(password) == 0 {
		missing = append(missing, apierr.FieldError{Field: adminPasswordField, Code: "required", Message: "请输入当前管理员密码"})
	}
	if len(missing) != 0 {
		return apierr.Validation(missing...)
	}
	if err := m.SensitiveOperationConfirmer.ConfirmSensitiveOperation(w, r, string(password), string(code), restoreAction, adminPasswordField, totpCodeField); err != nil {
		return err
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := m.stage(r.Context(), spool, passphrase); err != nil {
		_ = m.audit(r.Context(), m.DB, restoreAction, "", true)
		if errors.Is(err, errInvalidBackup) {
			return apierr.New(422, "invalid_backup", "备份口令错误、文件损坏或备份来自更新版本")
		}
		return fmt.Errorf("准备恢复: %w", err)
	}
	defer m.Restart()
	return httpapiRestoreAccepted(w)
}

func multipartError(err error) error {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return uploadTooLarge()
	}
	return apierr.BadRequest("恢复表单不完整或无效")
}

func uploadTooLarge() error { return apierr.New(413, "payload_too_large", "备份上传超过 1 GiB") }
