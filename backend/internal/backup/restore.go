package backup

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const (
	dbName             = "zfrp.db"
	keyName            = "secret.key"
	retiredDir         = ".restore-applied"
	stagePrefix        = ".restore-stage-"
	maxCredentialBytes = 4096
	credentialWarning  = "备份后新接入或更换凭证的节点需要用新的注册码重新接入；设备上运行的实例不会被自动删除。已从当前数据库删除的节点可能重新出现在备份里，请检查节点列表并吊销不再信任的凭证。"
	accountWarning     = "恢复会使当前会话失效。备份时的管理员旧密码及当时仍有效的两步验证恢复码会重新生效，定时备份口令也会恢复为旧口令。"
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
	if err := retirePrevious(dataDir, retired); err != nil {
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
		if !st.Mode().IsRegular() || name == keyName && st.Mode().Perm()&0o077 != 0 || st.Size() == 0 {
			return errors.New("恢复日志文件无效")
		}
	}
	if err := preserveBeforeSwitch(dataDir, marker); err != nil {
		return err
	}
	if err := syncDir(dataDir); err != nil {
		return err
	}
	if err := check("previous-synced"); err != nil {
		return err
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
	if err := retirePrevious(dataDir, retired); err != nil {
		return err
	}
	if err := check("retired-removed"); err != nil {
		return err
	}
	return syncDir(dataDir)
}

// The rename is the point of no return. A later sync error may leave the
// marker visible; tell the caller it committed and restart immediately.
func publishRestore(dataDir, stage string, check func(string) error) error {
	return publishRestoreWithSync(dataDir, stage, check, syncDir, nil)
}
func publishRestoreWithSync(dataDir, stage string, check func(string) error, sync func(string) error, warn func()) error {
	if check == nil {
		check = func(string) error { return nil }
	}
	if err := sync(stage); err != nil {
		return err
	}
	if err := check("stage-synced"); err != nil {
		return err
	}
	if err := os.Rename(stage, filepath.Join(dataDir, pendingDir)); err != nil {
		return err
	}
	if err := check("published"); err != nil && warn != nil {
		warn()
	}
	if err := sync(dataDir); err != nil {
		if warn != nil {
			warn()
		}
		return nil
	}
	_ = check("publication-synced")
	return nil
}

func preserveBeforeSwitch(root, marker string) error {
	previous := filepath.Join(marker, "previous")
	if st, err := os.Lstat(previous); err == nil {
		if !st.IsDir() {
			return errors.New("invalid previous restore directory")
		}
		return syncDir(marker)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	stage := filepath.Join(marker, ".previous-stage")
	if err := os.RemoveAll(stage); err != nil {
		return err
	}
	if err := os.Mkdir(stage, 0o700); err != nil {
		return err
	}
	if err := privateRestoreDirectory(stage, root); err != nil {
		return err
	}
	for _, name := range []string{dbName, dbName + "-wal", dbName + "-journal", keyName} {
		path := filepath.Join(root, name)
		st, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() {
			return errors.New("invalid live restore file")
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		if err := errors.Join(f.Sync(), f.Close()); err != nil {
			return err
		}
		if err := os.Link(path, filepath.Join(stage, name)); err != nil {
			return err
		}
	}
	if err := syncDir(stage); err != nil {
		return err
	}
	if err := os.Rename(stage, previous); err != nil {
		return err
	}
	return syncDir(marker)
}

func retirePrevious(root, retired string) error {
	previous := filepath.Join(retired, "previous")
	if _, err := os.Lstat(previous); err == nil {
		retained, err := os.MkdirTemp(root, "restore-previous-")
		if err != nil {
			return err
		}
		if err := syncDir(root); err != nil {
			return err
		}
		// Move the already chowned private directory itself, not its contents
		// into a directory that would be owned by the offline executor.
		if err := os.Remove(retained); err != nil {
			return err
		}
		if err := os.Rename(previous, retained); err != nil {
			return err
		}
		if err := syncDir(root); err != nil {
			return err
		}
		if err := syncDir(retired); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.RemoveAll(retired)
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
	err = checkCatalog(ctx, raw)
	if err == nil {
		err = validateDB(ctx, raw)
	}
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
	if live == nil {
		reference, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			db.Close()
			return nil, err
		}
		defer reference.Close()
		reference.SetMaxOpenConns(1)
		live = &store.DB{DB: reference}
		if _, err := live.Migrate(ctx); err != nil {
			db.Close()
			return nil, err
		}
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
			{`DELETE FROM backup_last_outcome`, nil}, // foreign operation history doesn't apply to this panel
			{`DELETE FROM backups`, nil},             // metadata for files that did not travel in this archive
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
	const query = `SELECT type,name,tbl_name,coalesce(sql,'') FROM sqlite_schema WHERE name NOT IN ('sqlite_stat1','sqlite_stat4') ORDER BY type,name COLLATE BINARY`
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

// pragma_table_list reports virtual and shadow tables without evaluating
// view definitions, table expressions, triggers or application SQL.
func checkCatalog(ctx context.Context, db *sql.DB) error {
	var bad, receiptTable int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type IN ('view','trigger')`).Scan(&bad); err != nil || bad != 0 {
		return errInvalidBackup
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_list WHERE schema='main' AND type IN ('virtual','shadow')`).Scan(&bad); err != nil || bad != 0 {
		return errInvalidBackup
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type='table' AND name='schema_migrations'`).Scan(&receiptTable); err != nil || receiptTable != 1 {
		return errInvalidBackup
	}
	return nil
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
	hooks, err := m.RestoreHooks.validated()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	if err := requireSpace(m.DataDir, archiveEstimate(upload)); err != nil {
		return err
	}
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
	key, _, err := decode(cancelReader{ctx, upload}, f, passphrase, localKey)
	defer clear(key)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := writeKey(filepath.Join(stage, keyName), key); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	validateCtx, cancelValidation := context.WithTimeout(ctx, 2*time.Minute+time.Duration(info.Size()/(64<<20))*30*time.Second)
	candidate, err := prepareDB(validateCtx, path, m.DB)
	validationErr := validateCtx.Err()
	cancelValidation()
	if validationErr != nil {
		if candidate != nil {
			candidate.Close()
		}
		return validationErr
	}
	if err != nil {
		return errInvalidBackup
	} // don't log attacker-controlled SQLite details
	defer candidate.Close()
	if err := invalidateRestoreState(ctx, candidate, store.Millis(time.Now()), append([]RestoreHook{preserveSecurityAndSchedule(m.DB, time.Now())}, hooks...)...); err != nil {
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
	published := false
	defer func() {
		if published || bytes.Equal(key, localKey) {
			return
		}
		recCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := durableTx(recCtx, m.DB.DB, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(recCtx, `UPDATE backups SET status='failed',error_message='local_archive_unavailable' WHERE id=?`, before.ID)
			return err
		}); err == nil {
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
	publishSync := m.publicationSync
	if publishSync == nil {
		publishSync = syncDir
	}
	err = publishRestoreWithSync(m.DataDir, stage, nil, publishSync, func() {
		if m.Log != nil {
			m.Log.Warn("恢复已发布；父目录同步失败，将立即重启重放")
		}
	})
	published = err == nil
	return err
}

func archiveEstimate(r io.Reader) int64 {
	if f, ok := r.(interface{ Stat() (os.FileInfo, error) }); ok {
		if st, err := f.Stat(); err == nil {
			return 2 * st.Size()
		}
	}
	if s, ok := r.(interface{ Len() int }); ok {
		return 2 * int64(s.Len())
	}
	return 2 * maxBackupLen
}

const uploadIdle = 30 * time.Second
const uploadTotal = 15 * time.Minute

type uploadReader struct {
	io.ReadCloser
	controller *http.ResponseController
	end        time.Time
	idle       time.Duration
}

func (r uploadReader) Read(p []byte) (int, error) {
	deadline := time.Now().Add(r.idle)
	if deadline.After(r.end) {
		deadline = r.end
	}
	if err := r.controller.SetReadDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return 0, err
	}
	return r.ReadCloser.Read(p)
}

func fieldOrder(field string) error {
	return apierr.Validation(apierr.FieldError{Field: field, Code: "invalid_order", Message: "字段须按 admin_password、可选 totp_code、passphrase、file 的顺序提交"})
}

func (m *Module) restore(w http.ResponseWriter, r *http.Request) error {
	if _, err := m.RestoreHooks.validated(); err != nil {
		return apierr.New(http.StatusNotImplemented, "not_implemented", err.Error())
	}
	if m.SensitiveOperationConfirmer == nil || m.Restart == nil {
		return apierr.NotImplemented(restoreAction)
	}
	if err := m.checkAvailable(w); err != nil {
		return err
	}
	if !m.upload.TryLock() {
		return busy()
	}
	defer m.upload.Unlock()
	if err := m.requireNoPending(); err != nil {
		return err
	}
	if r.ContentLength > maxBackupLen {
		return uploadTooLarge()
	}
	controller := http.NewResponseController(w)
	defer controller.SetReadDeadline(time.Time{})
	idle := m.uploadIdle
	if idle <= 0 {
		idle = uploadIdle
	}
	r.Body = http.MaxBytesReader(w, uploadReader{r.Body, controller, time.Now().Add(uploadTotal), idle}, maxBackupLen)
	reader, err := r.MultipartReader()
	if err != nil {
		return apierr.BadRequest("需要 multipart/form-data")
	}
	password, err := readRestoreField(reader, adminPasswordField)
	if err != nil {
		return err
	}
	defer clear(password)
	if len(password) == 0 {
		return apierr.Validation(apierr.FieldError{Field: adminPasswordField, Code: "required", Message: "请输入当前管理员密码"})
	}
	p, err := reader.NextRawPart()
	if err != nil {
		return restorePartError(err, "passphrase")
	}
	var code []byte
	if p.FormName() == totpCodeField {
		code, err = readRestoreCredential(p)
		if err != nil {
			return err
		}
		defer clear(code)
		p, err = reader.NextRawPart()
		if err != nil {
			return restorePartError(err, "passphrase")
		}
	}
	if p.FormName() != "passphrase" {
		return fieldOrder("passphrase")
	}
	passphrase, err := readRestoreCredential(p)
	if err != nil {
		return err
	}
	defer clear(passphrase)
	p, err = reader.NextRawPart()
	if err != nil {
		return restorePartError(err, "file")
	}
	if p.FormName() != "file" {
		return fieldOrder("file")
	}
	if err := m.SensitiveOperationConfirmer.ConfirmSensitiveOperation(w, r, string(password), string(code), restoreAction, adminPasswordField, totpCodeField); err != nil {
		return err
	}
	need := r.ContentLength
	if need < 0 {
		need = maxBackupLen
	}
	if err := requireSpace(m.DataDir, 2*need); err != nil {
		return restoreFailure(err)
	}
	spool, err := os.CreateTemp(m.DataDir, ".restore-upload-")
	if err != nil {
		return restoreFailure(err)
	}
	defer os.Remove(spool.Name())
	defer spool.Close()
	if _, err := io.Copy(spool, p); err != nil {
		if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
			return restoreFailure(err)
		}
		return multipartError(err)
	}
	if _, err := reader.NextRawPart(); err == nil {
		return fieldOrder("file")
	} else if !errors.Is(err, io.EOF) {
		return multipartError(err)
	}
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		return multipartError(err)
	}
	_ = controller.SetReadDeadline(time.Time{})
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return restoreFailure(err)
	}
	if err := m.waitForRestoreGate(r.Context(), 30*time.Second); err != nil {
		return err
	}
	defer m.gate.Unlock()
	if err := m.requireNoPending(); err != nil {
		return err
	}
	if err := m.stageOnline(r.Context(), spool, passphrase); err != nil {
		_ = m.audit(r.Context(), m.DB, restoreAction, "", true)
		if errors.Is(err, errInvalidBackup) {
			return apierr.New(422, "invalid_backup", "备份口令错误、文件损坏或数据库版本不兼容")
		}
		return restoreFailure(err)
	}
	if m.Log != nil {
		m.Log.Info("恢复已受理；重启时会在数据目录保留原始回退资料，确认恢复后可停机清理 restore-previous-* 目录")
	}
	defer m.Restart()
	return httpapiRestoreAccepted(w)
}

// Unlike a successfully published restore, a failed or panicking stage must
// not leave new agent connections gated until an unrelated restart.
func (m *Module) stageOnline(ctx context.Context, upload io.Reader, passphrase []byte) error {
	m.restoring.Store(true)
	staged := false
	defer func() {
		if !staged {
			m.restoring.Store(false)
		}
	}()
	err := m.stage(ctx, upload, passphrase)
	staged = err == nil
	return err
}

func restoreFailure(err error) error {
	code := failureCode(err)
	if code == "deadline_exceeded" {
		return apierr.New(504, "restore_validation_timeout", "恢复校验超时")
	}
	if code == "insufficient_space" {
		return apierr.New(507, code, "剩余磁盘空间不足")
	}
	return apierr.New(500, code, "无法准备恢复")
}

func restorePartError(err error, field string) error {
	if errors.Is(err, io.EOF) {
		return fieldOrder(field)
	}
	return multipartError(err)
}
func readRestoreField(reader *multipart.Reader, name string) ([]byte, error) {
	p, err := reader.NextRawPart()
	if err != nil {
		return nil, restorePartError(err, name)
	}
	if p.FormName() != name {
		return nil, fieldOrder(name)
	}
	return readRestoreCredential(p)
}
func readRestoreCredential(p *multipart.Part) ([]byte, error) {
	v, err := io.ReadAll(io.LimitReader(p, maxCredentialBytes+1))
	if err != nil {
		return nil, multipartError(err)
	}
	if len(v) > maxCredentialBytes {
		clear(v)
		return nil, apierr.Validation(apierr.FieldError{Field: p.FormName(), Code: "invalid_length", Message: "恢复凭证过长"})
	}
	return v, nil
}

func multipartError(err error) error {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return uploadTooLarge()
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return apierr.New(408, "upload_timeout", "恢复上传超时")
	}
	return apierr.BadRequest("恢复表单不完整或无效")
}

func uploadTooLarge() error { return apierr.New(413, "payload_too_large", "备份上传超过 1 GiB") }

func (m *Module) waitForRestoreGate(ctx context.Context, delay time.Duration) error {
	end := time.NewTimer(delay)
	defer end.Stop()
	retry := time.NewTicker(100 * time.Millisecond)
	defer retry.Stop()
	for {
		if !m.ready.Load() {
			return apierr.New(503, "backup_unavailable", "备份模块暂不可用")
		}
		if m.tryLock() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-end.C:
			return busy()
		case <-retry.C:
		}
	}
}
