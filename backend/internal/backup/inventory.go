package backup

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/store"
	"github.com/dingding229/ZFrp/backend/internal/version"
)

const columns = `id,file_name,trigger,status,size_bytes,sha256,app_version,schema_version,error_message,created_at,finished_at`
const insertBackup = `INSERT INTO backups (` + columns + `) VALUES (?,?,?,?,?,?,?,?,?,?,?)`

type Backup struct {
	ID       string     `json:"id"`
	FileName string     `json:"file_name"`
	Trigger  string     `json:"trigger"`
	Status   string     `json:"status"`
	Size     int64      `json:"size_bytes"`
	SHA256   string     `json:"sha256"`
	Version  string     `json:"app_version"`
	Schema   int        `json:"-"`
	Error    string     `json:"error"`
	Created  time.Time  `json:"created_at"`
	Finished *time.Time `json:"finished_at"`
}

func readBackup(row interface{ Scan(...any) error }) (Backup, error) {
	var b Backup
	var created int64
	var finished sql.NullInt64
	err := row.Scan(&b.ID, &b.FileName, &b.Trigger, &b.Status, &b.Size, &b.SHA256, &b.Version, &b.Schema, &b.Error, &created, &finished)
	b.Created = store.FromMillis(created)
	if finished.Valid {
		t := store.FromMillis(finished.Int64)
		b.Finished = &t
	}
	return b, err
}

func (b Backup) values() []any {
	var done any
	if b.Finished != nil {
		done = store.Millis(*b.Finished)
	}
	return []any{b.ID, b.FileName, b.Trigger, b.Status, b.Size, b.SHA256, b.Version, b.Schema, b.Error, store.Millis(b.Created), done}
}

func validID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for i := range len(id) {
		c := id[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func backupName(id string) string { return id + ".zfrpbak" }
func validArchiveName(name string) bool {
	return len(name) > len(".zfrpbak") && strings.HasSuffix(name, ".zfrpbak") && filepath.Base(name) == name && !strings.ContainsAny(name, "/\\\x00")
}

func (m *Module) ensureDir() error {
	if err := os.Mkdir(m.Dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	st, err := os.Lstat(m.Dir)
	if err != nil {
		return err
	}
	if !st.IsDir() || st.Mode().Perm()&0o077 != 0 {
		return errBackupDir
	}
	dir, err := os.Open(m.Dir)
	if err != nil {
		return err
	}
	if err := dir.Close(); err != nil {
		return err
	}
	return syncDir(filepath.Dir(m.Dir))
}

func (m *Module) audit(ctx context.Context, q store.Querier, action, id string, failed bool) error {
	return m.auditActor(ctx, q, "admin", action, id, failed)
}

func (m *Module) auditActor(ctx context.Context, q store.Querier, actor, action, id string, failed bool) error {
	if m.Audit == nil {
		return apierr.NotImplemented("auth.audit")
	}
	return m.Audit.Record(ctx, q, auth.AuditEntry{Actor: actor, Action: action, TargetType: "backup", TargetID: id, Failed: failed})
}

func (m *Module) changed(id string) {
	if m.Bus != nil {
		m.Bus.Publish(events.BackupChanged, id, nil)
	}
}

// Publish terminal results only after persisting them. Non-terminal
// invalidations still use changed, without a status payload.
func (m *Module) finished(id, status string) {
	if m.Bus != nil {
		m.Bus.Publish(events.BackupChanged, id, map[string]any{"status": status})
	}
}

func (m *Module) newRecord(ctx context.Context, trigger string) (Backup, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return Backup{}, err
	}
	id := hex.EncodeToString(nonce[:])
	schema, err := m.DB.SchemaVersion(ctx)
	if err != nil {
		return Backup{}, err
	}
	b := Backup{ID: id, FileName: backupName(id), Trigger: trigger, Status: "running", Version: version.Version, Schema: schema, Created: time.Now().UTC()}
	return b, nil
}

func (m *Module) start(ctx context.Context, trigger string, userAudit bool) (Backup, error) {
	b, err := m.newRecord(ctx, trigger)
	if err != nil {
		return b, err
	}
	id := b.ID
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, insertBackup, b.values()...); err != nil {
			return err
		}
		if trigger == "scheduled" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO backup_retention_managed (backup_id) VALUES (?)`, id); err != nil {
				return err
			}
		}
		if userAudit {
			return m.audit(ctx, tx, "backup.create", id, false)
		}
		return nil
	})
	if err == nil {
		m.changed(id)
	}
	return b, err
}

func (m *Module) artifact(ctx context.Context, b *Backup, passphrase, localKey []byte) (int64, string, error) {
	if err := m.ensureDir(); err != nil {
		return 0, "", err
	}
	name := b.FileName
	var dbSize int64
	if err := m.DB.QueryRowContext(ctx, `SELECT (SELECT page_count FROM pragma_page_count)*(SELECT page_size FROM pragma_page_size)`).Scan(&dbSize); err != nil {
		return 0, "", err
	}
	limit := maxLocalDBLen
	if passphrase != nil {
		limit = maxDBLen
	}
	if dbSize > limit {
		return 0, "", errTooLarge
	}
	need := 3 * dbSize
	if b.Trigger == "pre_migration" {
		need = dbSize
	}
	if err := requireSpace(m.Dir, need); err != nil {
		return 0, "", err
	}
	master, err := secret.LoadOrCreateKey(m.KeyPath, false)
	if err != nil {
		return 0, "", errKey
	}
	defer clear(master)
	stage, err := os.MkdirTemp(m.Dir, ".backup-stage-")
	if err != nil {
		return 0, "", err
	}
	defer os.RemoveAll(stage)
	path := filepath.Join(stage, dbName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, "", err
	}
	if err := f.Close(); err != nil {
		return 0, "", err
	}
	// VACUUM INTO reads one SQLite snapshot (including committed WAL pages).
	if _, err := m.DB.ExecContext(ctx, `VACUUM INTO ?`, path); err != nil {
		return 0, "", err
	}
	db, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer db.Close()
	snapshotSum := ""
	if b.Trigger == "pre_migration" {
		snapshotHash := sha256.New()
		size, err := io.Copy(snapshotHash, cancelReader{ctx, db})
		if err != nil {
			return 0, "", err
		}
		snapshotSum = hex.EncodeToString(snapshotHash.Sum(nil))
		reused, err := m.findPreMigration(ctx, b.Schema, snapshotSum, master)
		if err != nil {
			return 0, "", err
		}
		if reused != nil {
			*b = *reused
			return b.Size, b.SHA256, nil
		}
		if err := requireSpace(m.Dir, 2*size); err != nil {
			return 0, "", err
		}
		if _, err := db.Seek(0, io.SeekStart); err != nil {
			return 0, "", err
		}
	}
	out, err := os.OpenFile(filepath.Join(stage, "archive"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, "", err
	}
	hash := sha256.New()
	// Local backups use the active key unless the caller supplied the key that
	// is about to become active after restore.
	if passphrase == nil && localKey == nil {
		localKey = master
	}
	err = encode(cancelWriter{ctx, io.MultiWriter(out, hash)}, db, master, passphrase, localKey, b.Version)
	if err == nil {
		err = out.Sync()
	}
	if err = errors.Join(err, out.Close()); err != nil {
		return 0, "", err
	}
	st, err := os.Stat(out.Name())
	if err != nil {
		return 0, "", err
	}
	if err := ctx.Err(); err != nil {
		return 0, "", err
	}
	sum := hex.EncodeToString(hash.Sum(nil))
	if err := writeReceipt(stage, m.Dir, name, receipt{Trigger: b.Trigger, Version: b.Version, Schema: b.Schema, Size: st.Size(), SHA256: sum, ModifiedNS: st.ModTime().UnixNano(), SnapshotSHA256: snapshotSum}); err != nil {
		return 0, "", err
	}
	dst := filepath.Join(m.Dir, name)
	if err := os.Link(out.Name(), dst); err != nil {
		return 0, "", err
	}
	if err := syncDir(m.Dir); err != nil {
		return 0, "", err
	}
	return st.Size(), sum, nil
}

func (m *Module) finish(ctx context.Context, b *Backup, passphrase, localKey []byte) error {
	n, checksum, err := m.artifact(ctx, b, passphrase, localKey)
	b.Status, b.Size, b.SHA256 = "succeeded", n, checksum
	if err != nil {
		b.Status, b.Error = "failed", failureCode(err)
	}
	finished := time.Now().UTC()
	b.Finished = &finished
	return errors.Join(err, m.saveResult(ctx, b))
}

func (m *Module) saveResult(ctx context.Context, b *Backup) error {
	// Graceful shutdown still records the result of an interrupted operation.
	commit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := durableTx(commit, m.DB.DB, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(commit, `UPDATE backups SET status=?,size_bytes=?,sha256=?,error_message=?,finished_at=? WHERE id=? AND status='running'`, b.Status, b.Size, b.SHA256, b.Error, store.Millis(*b.Finished), b.ID)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed != 1 {
			return errors.New("找不到进行中的备份记录")
		}
		return recordOutcome(commit, tx, b.ID, b.Status, *b.Finished)
	}); err != nil {
		return err
	}
	m.finished(b.ID, b.Status)
	return nil
}

// CreatePreMigration writes a durable archive without using the backups table.
// The app owner invokes BeforeMigration only for an existing database with
// pending migrations while holding the data-dir lock. After migration, the
// runner or RegisterArchives imports this receipt into the new schema.
func (m *Module) CreatePreMigration(ctx context.Context) (Backup, error) {
	if !m.gate.TryLock() {
		return Backup{}, busy()
	}
	defer m.gate.Unlock()
	if err := m.requireNoPending(); err != nil {
		return Backup{}, err
	}
	b, err := m.newRecord(ctx, "pre_migration")
	if err != nil {
		return b, err
	}
	b.Size, b.SHA256, err = m.artifact(ctx, &b, nil, nil)
	if err != nil {
		return b, err
	}
	finished := time.Now().UTC()
	b.Status, b.Finished = "succeeded", &finished
	return b, nil
}

func startupBackup(db *store.DB, dataDir string) *Module {
	return New(Deps{DB: db, DataDir: dataDir, Dir: filepath.Join(dataDir, "backups"), KeyPath: filepath.Join(dataDir, keyName)})
}

func BeforeMigration(ctx context.Context, db *store.DB, dataDir string) (Backup, error) {
	m := startupBackup(db, dataDir)
	b, err := m.CreatePreMigration(ctx)
	return b, preMigrationError(m.Dir, err)
}

func preMigrationError(dir string, err error) error {
	if failureCode(err) == "insufficient_space" {
		return migrationSpaceError{dir, err}
	}
	return err
}

type migrationSpaceError struct {
	dir   string
	cause error
}

func (e migrationSpaceError) Error() string {
	return fmt.Sprintf("磁盘空间不足，请在备份目录 %q 所在磁盘腾出空间后重试", e.dir)
}

func (e migrationSpaceError) Unwrap() error { return e.cause }

func (m *Module) copyInventory(ctx context.Context, destination *store.DB) error {
	last, err := m.LatestOutcome(ctx)
	if err != nil {
		return err
	}
	rows, err := m.DB.QueryContext(ctx, `SELECT backup_id FROM backup_retention_managed`)
	if err != nil {
		return err
	}
	managed := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		managed[id] = true
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	rows, err = m.DB.QueryContext(ctx, `SELECT `+columns+` FROM backups WHERE status<>'running'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	return destination.Tx(ctx, func(tx *sql.Tx) error {
		for rows.Next() {
			b, err := readBackup(rows)
			if err != nil {
				return err
			}
			if !validID(b.ID) || !validArchiveName(b.FileName) {
				continue
			}
			if _, err := tx.ExecContext(ctx, insertBackup, b.values()...); err != nil {
				return err
			}
			if managed[b.ID] {
				if _, err := tx.ExecContext(ctx, `INSERT INTO backup_retention_managed (backup_id) VALUES (?)`, b.ID); err != nil {
					return err
				}
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if last != nil {
			_, err := tx.ExecContext(ctx, `INSERT INTO backup_last_outcome (slot,backup_id,status,finished_at,sequence) VALUES (1,?,?,?,?)`, last.ID, last.Status, store.Millis(last.FinishedAt), last.Sequence)
			return err
		}
		return rows.Err()
	})
}

func (m *Module) list(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	p, err := httpapi.ParsePage(r)
	if err != nil {
		return err
	}
	out := httpapi.Page[Backup]{Page: p.Page, PageSize: p.Size, Items: []Backup{}}
	if err := m.DB.QueryRowContext(ctx, `SELECT count(*) FROM backups`).Scan(&out.Total); err != nil {
		return err
	}
	rows, err := m.DB.QueryContext(ctx, `SELECT `+columns+` FROM backups ORDER BY created_at DESC,id DESC LIMIT ? OFFSET ?`, p.Size, p.Offset())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		b, err := readBackup(rows)
		if err != nil {
			return err
		}
		out.Items = append(out.Items, b)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return httpapi.WriteJSON(w, 200, out)
}

func passphraseError() error {
	return apierr.Validation(apierr.FieldError{Field: "passphrase", Code: "invalid_length", Message: "备份口令至少 10 个字符，最多 4096 字节"})
}

func validPassphrase(s string) bool {
	return utf8.ValidString(s) && utf8.RuneCountInString(s) >= 10 && len(s) <= maxCredentialBytes
}

func (m *Module) create(w http.ResponseWriter, r *http.Request) error {
	if !m.tryLock() {
		return busy()
	}
	queued := false
	defer func() {
		if !queued {
			m.gate.Unlock()
		}
	}()
	if err := m.requireNoPending(); err != nil {
		return err
	}
	var in struct {
		Passphrase string `json:"passphrase"`
	}
	if err := httpapi.ReadJSON(r, &in); err != nil {
		return apierr.BadRequest("备份请求无效")
	}
	if !validPassphrase(in.Passphrase) {
		return passphraseError()
	}
	b, err := m.start(r.Context(), "manual", true)
	if err != nil {
		return err
	}
	m.jobs <- backupJob{record: b, passphrase: []byte(in.Passphrase)}
	queued = true
	return httpapi.WriteJSON(w, 202, b)
}

func (m *Module) find(ctx context.Context, id string) (Backup, error) {
	if !validID(id) {
		return Backup{}, apierr.NotFound("备份")
	}
	b, err := readBackup(m.DB.QueryRowContext(ctx, `SELECT `+columns+` FROM backups WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Backup{}, apierr.NotFound("备份")
	}
	if err != nil {
		return Backup{}, err
	}
	if !validArchiveName(b.FileName) {
		return Backup{}, errors.New("备份文件名无效")
	}
	return b, nil
}

func (m *Module) download(w http.ResponseWriter, r *http.Request) error {
	b, err := m.find(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	if b.Status == "running" {
		return apierr.NotFound("备份文件")
	}
	if err := m.ensureDir(); err != nil {
		return err
	}
	path := filepath.Join(m.Dir, b.FileName)
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return apierr.NotFound("备份文件")
	}
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0o077 != 0 {
		return apierr.NotFound("备份文件")
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return apierr.NotFound("备份文件")
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if err := m.audit(r.Context(), m.DB, "backup.download", b.ID, false); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": b.FileName}))
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, b.FileName, b.Created, f)
	return nil
}

func (m *Module) delete(w http.ResponseWriter, r *http.Request) error {
	// Allow an administrator to free space even when registration failed.
	// Still serialize against registration, backup, and restore.
	if !m.gate.TryLock() {
		return busy()
	}
	defer m.gate.Unlock()
	if err := m.requireNoPending(); err != nil {
		return err
	}
	b, err := m.find(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	if b.Status == "running" {
		return busy()
	}
	if err := m.ensureDir(); err != nil {
		return backupUnavailable(w, failureCode(err))
	}
	if err := m.remove(r.Context(), b, "admin"); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (m *Module) remove(ctx context.Context, b Backup, actor string) error {
	if !validID(b.ID) || !validArchiveName(b.FileName) {
		return errors.New("备份文件名无效")
	}
	if err := m.ensureDir(); err != nil {
		return err
	}
	if err := durableTx(ctx, m.DB.DB, func(tx *sql.Tx) error {
		if err := m.auditActor(ctx, tx, actor, "backup.delete", b.ID, false); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM backups WHERE id=?`, b.ID)
		return err
	}); err != nil {
		return err
	}
	m.changed(b.ID)
	if err := removeIfPresent(filepath.Join(m.Dir, b.FileName)); err != nil {
		return err
	}
	if err := removeIfPresent(filepath.Join(m.Dir, receiptName(b.FileName))); err != nil {
		return err
	}
	return syncDir(m.Dir)
}

func httpapiRestoreAccepted(w http.ResponseWriter) error {
	return httpapi.WriteJSON(w, 202, map[string]string{"message": accountWarning + credentialWarning})
}
