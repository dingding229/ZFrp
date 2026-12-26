package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/store"
	"github.com/dingding229/ZFrp/backend/internal/version"
)

func TestInventoryRetainsOrphansAndMarksUnavailable(t *testing.T) {
	a, b := fixture(t), fixture(t)
	archive := portable(t, a)
	must(t, b.ensureDir())
	must(t, os.WriteFile(filepath.Join(b.Dir, "copied-from-another-panel.zfrpbak"), archive, 0o600))
	must(t, os.WriteFile(filepath.Join(b.Dir, "truncated.zfrpbak"), archive[:5], 0o600))
	temporary, err := os.MkdirTemp(b.Dir, ".backup-stage-")
	must(t, err)
	local, err := a.CreatePreMigration(t.Context())
	must(t, err)
	localBytes, err := os.ReadFile(filepath.Join(a.Dir, local.FileName))
	must(t, err)
	must(t, os.WriteFile(filepath.Join(b.Dir, local.FileName), localBytes, 0o600))
	must(t, b.cleanup(t.Context()))
	must(t, b.cleanup(t.Context()))
	scalar(t, b.DB, `SELECT count(*) FROM backups WHERE status='failed'`, 3)
	scalar(t, b.DB, `SELECT error_message FROM backups WHERE file_name='copied-from-another-panel.zfrpbak'`, "archive_needs_passphrase")
	scalar(t, b.DB, `SELECT error_message FROM backups WHERE file_name='truncated.zfrpbak'`, "archive_damaged")
	scalar(t, b.DB, `SELECT count(*) FROM backups WHERE error_message='local_archive_unavailable'`, 1)
	if _, err := os.Stat(temporary); !os.IsNotExist(err) {
		t.Fatal("private temporary directory not cleared")
	}
	for _, name := range []string{"copied-from-another-panel.zfrpbak", "truncated.zfrpbak", local.FileName} {
		_, err := os.Stat(filepath.Join(b.Dir, name))
		must(t, err)
	}
}

func TestRetentionRecoversAfterSimulatedLostWALCommit(t *testing.T) {
	m := fixture(t)
	old, err := m.start(t.Context(), "scheduled", false)
	must(t, err)
	must(t, m.finish(t.Context(), &old, []byte(testPhrase), nil))
	fresh, err := m.start(t.Context(), "scheduled", false)
	must(t, err)
	sqlExec(t, m.DB, `UPDATE backups SET created_at=created_at+86400000 WHERE id=?`, old.ID)
	// Capture an independently persisted pre-commit SQLite image. After the
	// new file and old-file deletion are durable, replace only the database
	// with that stale image, explicitly discarding both later WAL commits.
	stale := filepath.Join(m.DataDir, "simulated-durable.db")
	sqlExec(t, m.DB, `VACUUM INTO ?`, stale)
	must(t, m.finish(t.Context(), &fresh, []byte(testPhrase), nil))
	must(t, m.pruneScheduled(t.Context(), fresh.ID, 1))
	if _, err := os.Stat(filepath.Join(m.Dir, old.FileName)); !os.IsNotExist(err) {
		t.Fatal("pruning removed the fresh backup or failed", err)
	}
	must(t, m.DB.Close())
	for _, suffix := range []string{"-wal", "-shm"} {
		must(t, removeIfPresent(filepath.Join(m.DataDir, dbName+suffix)))
	}
	must(t, os.Rename(stale, filepath.Join(m.DataDir, dbName)))
	db, err := store.Open(t.Context(), filepath.Join(m.DataDir, dbName))
	must(t, err)
	defer db.Close()
	m.DB = db
	scalar(t, db, `SELECT count(*) FROM backups WHERE status='running'`, 1)
	must(t, m.cleanup(t.Context()))
	recovered, err := m.find(t.Context(), fresh.ID)
	must(t, err)
	if recovered.Status != "succeeded" || recovered.SHA256 != fresh.SHA256 {
		t.Fatalf("durable file wasn't reconciled: %+v", recovered)
	}
	scalar(t, db, `SELECT count(*) FROM backups WHERE status='succeeded'`, 1)
}

func TestPublishedRestoreReturnsAcceptedOnDirectorySyncFailure(t *testing.T) {
	src, dst := fixture(t), fixture(t)
	sqlExec(t, src.DB, `INSERT INTO settings VALUES ('new','1',1)`)
	dst.SensitiveOperationConfirmer = confirmFunc(func(http.ResponseWriter, *http.Request, string, string, string, string, string) error { return nil })
	restarted := false
	dst.Restart = func() { restarted = dst.Restoring() }
	injected := false
	dst.publicationSync = func(path string) error {
		if path == dst.DataDir {
			injected = dst.Restoring()
			return syscall.EIO
		}
		return syncDir(path)
	}
	w := httptest.NewRecorder()
	if err := dst.restore(w, upload(t, []byte("invalid backup"), "current-password", "")); err == nil || dst.Restoring() {
		t.Fatalf("failed restore left availability gate stuck: %v", err)
	}
	must(t, dst.restore(w, upload(t, portable(t, src), "current-password", "")))
	if !injected || !restarted || w.Code != 202 {
		t.Fatalf("restore didn't commit/restart: injected %t restarted %t code %d", injected, restarted, w.Code)
	}
	must(t, dst.DB.Close())
	must(t, ApplyPending(dst.DataDir))
	db, err := store.Open(t.Context(), filepath.Join(dst.DataDir, dbName))
	must(t, err)
	defer db.Close()
	scalar(t, db, `SELECT value FROM settings WHERE key='new'`, "1")
}

func TestOnlineRestorePanicClearsAvailabilityGate(t *testing.T) {
	src, dst := fixture(t), fixture(t)
	archive := portable(t, src)
	dst.SensitiveOperationConfirmer = confirmFunc(func(http.ResponseWriter, *http.Request, string, string, string, string, string) error { return nil })
	restarted := false
	dst.Restart = func() { restarted = true }
	const injected = "panic before publication"
	dst.publicationSync = func(string) error {
		if !dst.Restoring() {
			t.Error("agent connections were not gated during staging")
		}
		panic(injected)
	}
	func() {
		defer func() {
			if got := recover(); got != injected {
				t.Fatalf("stage panic not propagated: %v", got)
			}
		}()
		_ = dst.restore(httptest.NewRecorder(), upload(t, archive, "current-password", ""))
	}()
	if dst.Restoring() || restarted {
		t.Fatal("panic left the gate set or requested a restart")
	}
	dst.publicationSync = nil
	w := httptest.NewRecorder()
	must(t, dst.restore(w, upload(t, archive, "current-password", "")))
	if !dst.Restoring() || !restarted || w.Code != http.StatusAccepted {
		t.Fatalf("subsequent restore was not kept gated until restart: %d", w.Code)
	}
}

func TestRestoreKeepsRetentionRevocationsAndTOTPReplayBarrier(t *testing.T) {
	src, dst := fixture(t), fixture(t)
	sqlExec(t, src.DB, `INSERT INTO backup_schedule (id,enabled,time_of_day,interval_days,keep_count,last_run_at,passphrase_enc,updated_at) VALUES (1,1,'01:00',1,1,1,?,1)`, src.Secrets.Seal(scheduleContext, []byte(testPhrase)))
	sqlExec(t, dst.DB, `INSERT INTO backup_schedule (id,enabled,time_of_day,interval_days,keep_count,updated_at) VALUES (1,0,'02:00',2,30,1)`)
	for _, m := range []*Module{src, dst} {
		sqlExec(t, m.DB, `INSERT INTO nodes (id,name,role,created_at,updated_at) VALUES ('n','node','frps',1,1)`)
		sqlExec(t, m.DB, `INSERT INTO node_credentials (id,node_id,secret_hash,status,created_at) VALUES ('c','n',x'01','active',1)`)
		sqlExec(t, m.DB, `INSERT INTO admin (id,username,password_hash,totp_enabled,password_changed_at,created_at,updated_at) VALUES (1,'admin','test',1,1,1,1)`)
	}
	futureStep := time.Now().Unix()/30 + 5
	sqlExec(t, dst.DB, `UPDATE admin SET totp_last_step=?`, futureStep)
	sqlExec(t, dst.DB, `UPDATE node_credentials SET status='revoked',revoked_at=2`)
	retained, err := dst.start(t.Context(), "scheduled", false)
	must(t, err)
	must(t, dst.finish(t.Context(), &retained, []byte(testPhrase), nil))
	must(t, dst.stage(t.Context(), bytes.NewReader(portable(t, src)), []byte(testPhrase)))
	must(t, dst.DB.Close())
	must(t, ApplyPending(dst.DataDir))
	db, err := store.Open(t.Context(), filepath.Join(dst.DataDir, dbName))
	must(t, err)
	defer db.Close()
	scalar(t, db, `SELECT status FROM node_credentials WHERE id='c'`, "revoked")
	scalar(t, db, `SELECT totp_last_step FROM admin`, futureStep)
	s, _, err := getSchedule(t.Context(), db)
	must(t, err)
	if s.KeepCount != 30 || !s.Enabled || !s.HasPassphrase || s.LastRunAt == nil || time.Since(*s.LastRunAt) > time.Minute || due(s, time.Now().UTC()) {
		t.Fatalf("invalid restored schedule: %+v", s)
	}
	_, err = os.Stat(filepath.Join(dst.Dir, retained.FileName))
	must(t, err)
}

func TestPreMigrationRollbackIgnoresProducerAndDoesNotNeedInventory(t *testing.T) {
	m := fixture(t)
	oldVersion := version.Version
	defer func() { version.Version = oldVersion }()
	sqlExec(t, m.DB, `INSERT INTO settings VALUES ('old','1',1)`)
	version.Version = "9999.0.0"
	before, err := BeforeMigration(t.Context(), m.DB, m.DataDir)
	must(t, err)
	scalar(t, m.DB, `SELECT count(*) FROM backups`, 0)
	must(t, RegisterArchives(t.Context(), m.DB, m.DataDir))
	scalar(t, m.DB, `SELECT count(*) FROM backups WHERE trigger='pre_migration' AND status='succeeded'`, 1)
	path := filepath.Join(m.Dir, before.FileName)
	// SQLite commits each migration separately: apply one schema change with
	// a receipt, then roll back actual SQL for the next failed migration.
	must(t, m.DB.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`CREATE TABLE future_state (id INTEGER PRIMARY KEY); INSERT INTO schema_migrations (version,name,checksum,applied_at) VALUES (999998,'first_new','future',1); UPDATE settings SET value='2' WHERE key='old'`)
		return err
	}))
	if err := m.DB.Tx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`CREATE TABLE partial_state (id INTEGER PRIMARY KEY)`); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO partial_state(no_such_column) VALUES (1)`)
		return err
	}); err == nil {
		t.Fatal("expected second migration to fail")
	}
	scalar(t, m.DB, `SELECT count(*) FROM sqlite_schema WHERE name='partial_state'`, 0)
	version.Version = "1.0.0" // older reader, same supported schema as the archive
	must(t, m.DB.Close())
	unlock, err := offlineLock(m.DataDir)
	must(t, err)
	if err := RestoreOffline(t.Context(), m.DataDir, path, strings.NewReader(""), testRestoreHooks()); err == nil {
		t.Fatal("offline recovery did not respect app lock")
	}
	must(t, unlock())
	must(t, RestoreOffline(t.Context(), m.DataDir, path, strings.NewReader(""), testRestoreHooks()))
	db, err := store.Open(t.Context(), filepath.Join(m.DataDir, dbName))
	must(t, err)
	defer db.Close()
	_, err = db.Migrate(t.Context())
	must(t, err)
	scalar(t, db, `SELECT value FROM settings WHERE key='old'`, "1")
	kept, err := filepath.Glob(filepath.Join(m.DataDir, "restore-previous-*", dbName))
	must(t, err)
	if len(kept) != 1 {
		t.Fatalf("missing retained prior DB: %v", kept)
	}
	last, err := store.Open(t.Context(), kept[0])
	must(t, err)
	defer last.Close()
	scalar(t, last, `SELECT value FROM settings WHERE key='old'`, "2")
	scalar(t, last, `SELECT count(*) FROM sqlite_schema WHERE name='future_state'`, 1)
	scalar(t, db, `SELECT count(*) FROM sqlite_schema WHERE name='future_state'`, 0)
}

func TestRejectSQLiteCatalogAndDatabaseCorruption(t *testing.T) {
	for _, tc := range []struct{ name, sql string }{
		{"view", `CREATE VIEW unexpected_view AS SELECT 1`},
		{"trigger", `CREATE TRIGGER unexpected_trigger AFTER UPDATE ON settings BEGIN SELECT 1; END`},
		{"broken-foreign-key", `INSERT INTO node_credentials (id,node_id,secret_hash,status,created_at) VALUES ('c','missing',x'01','active',1)`},
		{"damaged-page", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, dst := fixture(t), fixture(t)
			src.DB.SetMaxOpenConns(1)
			if tc.name == "broken-foreign-key" {
				sqlExec(t, src.DB, `PRAGMA foreign_keys=OFF`)
			}
			if tc.sql != "" {
				sqlExec(t, src.DB, tc.sql)
			}
			var data []byte
			if tc.name == "damaged-page" {
				path := filepath.Join(src.DataDir, "bad-page.db")
				sqlExec(t, src.DB, `VACUUM INTO ?`, path)
				f, err := os.OpenFile(path, os.O_RDWR, 0o600)
				must(t, err)
				defer f.Close()
				_, err = f.WriteAt([]byte{0xff}, 100)
				must(t, err)
				key, err := secret.LoadOrCreateKey(src.KeyPath, false)
				must(t, err)
				var payload bytes.Buffer
				must(t, encode(&payload, f, key, []byte(testPhrase), nil, "dev"))
				data = payload.Bytes()
			} else {
				data = portable(t, src)
			}
			if err := dst.stage(t.Context(), bytes.NewReader(data), []byte(testPhrase)); !errors.Is(err, errInvalidBackup) {
				t.Fatalf("malformed SQLite was not rejected: %v", err)
			}
			scalar(t, dst.DB, `SELECT count(*) FROM backups`, 0)
		})
	}
}

func TestUploadOrderAndStallDoNotHoldBackupGate(t *testing.T) {
	m := fixture(t)
	var b bytes.Buffer
	bad := multipart.NewWriter(&b)
	part, err := bad.CreateFormFile("file", "wrong-order")
	must(t, err)
	_, err = part.Write([]byte("x"))
	must(t, err)
	must(t, bad.Close())
	wrong := httptest.NewRequest("POST", "/restore", &b)
	wrong.Header.Set("Content-Type", bad.FormDataContentType())
	m.SensitiveOperationConfirmer = confirmFunc(func(http.ResponseWriter, *http.Request, string, string, string, string, string) error {
		t.Fatal("confirmed unordered request")
		return nil
	})
	if e := apierr.From(m.restore(httptest.NewRecorder(), wrong)); e.Status != 422 || e.Code != "validation_failed" {
		t.Fatalf("invalid order not rejected: %+v", e)
	}
	reached := make(chan struct{})
	m.SensitiveOperationConfirmer = confirmFunc(func(http.ResponseWriter, *http.Request, string, string, string, string, string) error {
		close(reached)
		return nil
	})
	m.uploadIdle = 300 * time.Millisecond
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := m.restore(w, r); err != nil {
			w.WriteHeader(apierr.From(err).Status)
		}
	}))
	defer server.Close()
	pr, pw := io.Pipe()
	defer pw.Close()
	good := multipart.NewWriter(pw)
	go func() {
		if err := good.WriteField("admin_password", "current-password"); err != nil {
			return
		}
		if err := good.WriteField("passphrase", testPhrase); err != nil {
			return
		}
		_, _ = good.CreateFormFile("file", "stall.zfrpbak")
		// Do not send content or the terminating form boundary.
	}()
	status := make(chan int, 1)
	go func() {
		r, err := http.NewRequestWithContext(t.Context(), "POST", server.URL, pr)
		if err != nil {
			status <- 0
			return
		}
		r.Header.Set("Content-Type", good.FormDataContentType())
		client := server.Client()
		client.Timeout = 3 * time.Second
		resp, err := client.Do(r)
		if err != nil {
			status <- 0
			return
		}
		resp.Body.Close()
		status <- resp.StatusCode
	}()
	select {
	case <-reached:
	case <-time.After(2 * time.Second):
		t.Fatal("confirmation did not happen before file body arrived")
	}
	if !m.tryLock() {
		t.Fatal("upload blocked backup gate")
	}
	m.gate.Unlock()
	if e := apierr.From(m.restore(httptest.NewRecorder(), upload(t, nil, "password", ""))); e.Status != 409 {
		t.Fatalf("second upload not rejected: %+v", e)
	}
	select {
	case got := <-status:
		if got != 408 {
			t.Fatalf("stalled HTTP upload returned %d", got)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("upload did not expire")
	}
}

func TestSpaceAndFailureCodes(t *testing.T) {
	if err := requireSpace(t.TempDir(), 1<<62); !errors.Is(err, errSpace) {
		t.Fatalf("space check accepted oversized request: %v", err)
	}
	if e := apierr.From(restoreFailure(&os.PathError{Op: "write", Path: "test-sensitive-path", Err: syscall.ENOSPC})); e.Status != 507 || strings.Contains(e.Error(), "test-sensitive-path") {
		t.Fatalf("wrong space error: %v", e)
	}
	if e := failureCode(errTooLarge); e != "database_too_large" {
		t.Fatal(e)
	}
}

func TestDurableBackupTransactionUsesFullSynchronous(t *testing.T) {
	m := fixture(t)
	m.DB.SetMaxOpenConns(1)
	must(t, durableTx(t.Context(), m.DB.DB, func(tx *sql.Tx) error {
		var synchronous int
		if err := tx.QueryRow(`PRAGMA synchronous`).Scan(&synchronous); err != nil {
			return err
		}
		if synchronous != 2 {
			t.Fatalf("commit not using SQLite synchronous FULL: %d", synchronous)
		}
		return nil
	}))
	scalar(t, m.DB, `PRAGMA synchronous`, 1)
}

func TestPreMigrationSnapshotDoesNotRequireBackupsTable(t *testing.T) {
	m := fixture(t)
	sqlExec(t, m.DB, `DROP TABLE backups`)
	b, err := BeforeMigration(t.Context(), m.DB, m.DataDir)
	must(t, err)
	if b.Status != "succeeded" {
		t.Fatal(b)
	}
	_, err = os.Stat(filepath.Join(m.Dir, b.FileName))
	must(t, err)
}

type noAgentAuth struct{}

func (noAgentAuth) AuthenticateAgent(*http.Request) (httpapi.Principal, error) {
	return httpapi.Principal{}, apierr.Unauthorized()
}

func TestRestoreWithRealS1Confirmation(t *testing.T) {
	src, dst := fixture(t), fixture(t)
	archive := portable(t, src)
	log := slog.New(slog.DiscardHandler)
	au := auth.New(auth.Deps{DB: dst.DB, Secrets: dst.Secrets, Log: log, Bus: events.NewBus(), SetupToken: "fixture-initialization"})
	dst.SensitiveOperationConfirmer = au
	dst.Audit = au
	handler, err := httpapi.New(httpapi.Options{Log: log, AdminAuth: au, AgentAuth: noAgentAuth{}, Ready: dst.DB.PingContext, Modules: []httpapi.Module{au, dst}})
	must(t, err)
	setup := httptest.NewRequest("POST", httpapi.Prefix+"/auth/setup", strings.NewReader(`{"setup_token":"fixture-initialization","username":"owner","password":"test-current-password"}`))
	setup.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, setup)
	if w.Code != 201 || len(w.Result().Cookies()) == 0 {
		t.Fatalf("setup failed: %d %s", w.Code, w.Body.String())
	}
	cookie := w.Result().Cookies()[0]
	recovery := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x5f}, 16))
	digest := sha256.Sum256([]byte(recovery))
	sqlExec(t, dst.DB, `UPDATE admin SET totp_enabled=1 WHERE id=1`)
	sqlExec(t, dst.DB, `INSERT INTO admin_recovery_codes (code_hash) VALUES (?)`, digest[:])
	send := func(code string) *httptest.ResponseRecorder {
		r := upload(t, archive, "test-current-password", code)
		r.URL.Path = httpapi.Prefix + "/backups/restore"
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	w = send("")
	if w.Code != 422 || !strings.Contains(w.Body.String(), `"field":"totp_code"`) || !strings.Contains(w.Body.String(), "totp_required") {
		t.Fatalf("missing real factor wasn't rejected: %d %s", w.Code, w.Body.String())
	}
	scalar(t, dst.DB, `SELECT count(*) FROM backups`, 0)
	w = send(recovery)
	if w.Code != 202 {
		t.Fatalf("real S1 recovery code declined: %d %s", w.Code, w.Body.String())
	}
	scalar(t, dst.DB, `SELECT count(*) FROM admin_recovery_codes WHERE used_at IS NOT NULL`, 1)
	scalar(t, dst.DB, `SELECT count(*) FROM audit_logs WHERE action='backup.restore' AND result='success'`, 1)
}

func testRestoreHooks() RestoreHooks {
	noop := func(context.Context, store.Querier) error { return nil }
	return RestoreHooks{Instance: noop, Release: noop, Alert: noop}
}

func TestOfflineFromUnreadableDBRetainsRediscoveredScheduledBackups(t *testing.T) {
	src, m := fixture(t), fixture(t)
	sqlExec(t, src.DB, `INSERT INTO backup_schedule (id,enabled,time_of_day,interval_days,keep_count,passphrase_enc,updated_at) VALUES (1,1,'00:00',1,1,?,1)`, src.Secrets.Seal(scheduleContext, []byte(testPhrase)))
	sqlExec(t, src.DB, `INSERT INTO nodes (id,name,role,created_at,updated_at) VALUES ('n','node','frps',1,1)`)
	sqlExec(t, src.DB, `INSERT INTO node_credentials (id,node_id,secret_hash,status,created_at) VALUES ('c','n',x'01','active',1)`)
	archive := filepath.Join(src.DataDir, "portable.zfrpbak")
	must(t, os.WriteFile(archive, portable(t, src), 0o600))
	var old []Backup
	for i := 0; i < 2; i++ {
		b, err := m.start(t.Context(), "scheduled", false)
		must(t, err)
		must(t, m.finish(t.Context(), &b, []byte(testPhrase), nil))
		old = append(old, b)
	}
	must(t, m.DB.Close())
	must(t, os.WriteFile(filepath.Join(m.DataDir, dbName), []byte("invalid sqlite"), 0o600))
	// N3: recovering a portable archive must not require the corrupt old key.
	must(t, os.WriteFile(m.KeyPath, []byte("invalid key"), 0o600))
	if err := RestoreOffline(t.Context(), m.DataDir, archive, strings.NewReader(testPhrase), RestoreHooks{}); !errors.Is(err, errRestoreHooks) {
		t.Fatalf("accepted missing modules: %v", err)
	}
	failed := errors.New("fixture refuses restore")
	hooks := testRestoreHooks()
	hooks.Release = func(context.Context, store.Querier) error { return failed }
	if err := RestoreOffline(t.Context(), m.DataDir, archive, strings.NewReader(testPhrase), hooks); err == nil {
		t.Fatal("hook failure was ignored")
	}
	raw, err := os.ReadFile(filepath.Join(m.DataDir, dbName))
	must(t, err)
	if string(raw) != "invalid sqlite" {
		t.Fatal("live DB changed on hook failure")
	}
	ran := 0
	hook := func(ctx context.Context, q store.Querier) error {
		ran++
		var status string
		if err := q.QueryRowContext(ctx, `SELECT status FROM node_credentials WHERE id='c'`).Scan(&status); err != nil {
			return err
		}
		if status != "revoked" {
			t.Fatalf("offline hook saw non-revoked credential: %s", status)
		}
		_, err := q.ExecContext(ctx, `INSERT INTO settings VALUES ('offline-hook','1',1)`)
		return err
	}
	hooks.Release = hook
	must(t, RestoreOffline(t.Context(), m.DataDir, archive, strings.NewReader(testPhrase), hooks))
	if ran != 1 {
		t.Fatalf("hook ran %d times", ran)
	}
	db, err := store.Open(t.Context(), filepath.Join(m.DataDir, dbName))
	must(t, err)
	defer db.Close()
	m.DB = db
	key, err := secret.LoadOrCreateKey(m.KeyPath, false)
	must(t, err)
	m.Secrets, err = secret.NewBox(key)
	must(t, err)
	m.Settings = fixedSettings{}
	scalar(t, db, `SELECT status FROM node_credentials WHERE id='c'`, "revoked")
	scalar(t, db, `SELECT count(*) FROM audit_logs WHERE action='backup.restore' AND actor='system' AND result='success'`, 1)
	scalar(t, db, `SELECT value FROM settings WHERE key='offline-hook'`, "1")
	must(t, m.cleanup(t.Context()))
	scalar(t, db, `SELECT count(*) FROM backups WHERE trigger='scheduled' AND status='succeeded'`, 2)
	scalar(t, db, `SELECT count(*) FROM backup_retention_managed`, 0)
	must(t, m.tick(t.Context(), time.Now().UTC().AddDate(0, 0, 1)))
	scalar(t, db, `SELECT count(*) FROM backups WHERE trigger='scheduled' AND status='succeeded'`, 3)
	scalar(t, db, `SELECT count(*) FROM backup_retention_managed`, 1)
	for _, b := range old {
		_, err := os.Stat(filepath.Join(m.Dir, b.FileName))
		must(t, err)
	}
	must(t, m.remove(t.Context(), old[0], "admin"))
	if _, err := os.Stat(filepath.Join(m.Dir, old[0].FileName)); !os.IsNotExist(err) {
		t.Fatalf("manual deletion not applied: %v", err)
	}
}

func TestPreMigrationDeduplicatesOnlyUnchangedSnapshot(t *testing.T) {
	m := fixture(t)
	one, err := BeforeMigration(t.Context(), m.DB, m.DataDir)
	must(t, err)
	two, err := BeforeMigration(t.Context(), m.DB, m.DataDir)
	must(t, err)
	if two.ID != one.ID {
		t.Fatalf("retry duplicated %s as %s", one.ID, two.ID)
	}
	sqlExec(t, m.DB, `INSERT INTO settings VALUES ('changed','1',1)`)
	three, err := BeforeMigration(t.Context(), m.DB, m.DataDir)
	must(t, err)
	if three.ID == two.ID {
		t.Fatal("a changed source reused an older archive")
	}
	names, err := filepath.Glob(filepath.Join(m.Dir, "*.zfrpbak"))
	must(t, err)
	if len(names) != 2 {
		t.Fatalf("wrong number of unique snapshots: %d", len(names))
	}
}

func TestUnavailableBackupRunnerRetriesWithoutStoppingPanel(t *testing.T) {
	m := fixture(t)
	m.ready.Store(false)
	must(t, os.Mkdir(m.Dir, 0o755))
	must(t, os.Chmod(m.Dir, 0o755))
	m.recheckInterval = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- m.Run(ctx) }()
	until := func(check func() bool) {
		t.Helper()
		end := time.NewTimer(2 * time.Second)
		defer end.Stop()
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for !check() {
			select {
			case <-end.C:
				t.Fatal("state did not change")
			case err := <-finished:
				t.Fatalf("backup runner exited: %v", err)
			case <-tick.C:
			}
		}
	}
	until(func() bool { return m.failure.Load() != nil })
	off := apierr.From(m.available(m.download)(httptest.NewRecorder(), httptest.NewRequest("GET", "/backups/unused/download", nil)))
	if off.Status != 503 || off.Code != "backup_unavailable" || !strings.Contains(off.Message, "backup_directory_permissions") {
		t.Fatalf("wrong unavailable response: %+v", off)
	}
	log := slog.New(slog.DiscardHandler)
	au := auth.New(auth.Deps{DB: m.DB, Secrets: m.Secrets, Log: log})
	panel, err := httpapi.New(httpapi.Options{Log: log, AdminAuth: au, AgentAuth: noAgentAuth{}, Ready: m.DB.PingContext, Modules: []httpapi.Module{au, m}})
	must(t, err)
	public := httptest.NewRecorder()
	panel.ServeHTTP(public, httptest.NewRequest("GET", httpapi.Prefix+"/auth/setup", nil))
	if public.Code != 200 {
		t.Fatalf("panel auth unavailable: %d", public.Code)
	}
	sqlExec(t, m.DB, `INSERT INTO settings VALUES ('panel-still-available','1',1)`)
	must(t, os.Chmod(m.Dir, 0o700))
	until(m.ready.Load)
	w := httptest.NewRecorder()
	must(t, m.list(w, httptest.NewRequest("GET", "/backups", nil)))
	if w.Code != 200 {
		t.Fatalf("backup API remained disabled: %d", w.Code)
	}
	cancel()
	must(t, <-finished)
}

func TestLatestOutcomeIgnoresRegistrationAndSurvivesDeletion(t *testing.T) {
	src, m := fixture(t), fixture(t)
	raw := portable(t, src)
	must(t, m.ensureDir())
	must(t, os.WriteFile(filepath.Join(m.Dir, "import.zfrpbak"), raw, 0o600))
	must(t, m.cleanup(t.Context()))
	if last, err := m.LatestOutcome(t.Context()); err != nil || last != nil {
		t.Fatalf("rediscovered file produced an outcome: %+v %v", last, err)
	}
	one, err := m.start(t.Context(), "manual", true)
	must(t, err)
	must(t, m.finish(t.Context(), &one, []byte(testPhrase), nil))
	first, err := m.LatestOutcome(t.Context())
	must(t, err)
	if first == nil || first.ID != one.ID || first.Status != "succeeded" || first.FinishedAt.IsZero() {
		t.Fatalf("unexpected latest outcome: %+v", first)
	}
	two, err := m.start(t.Context(), "manual", true)
	must(t, err)
	earlier := first.FinishedAt.Add(-time.Hour)
	two.Status, two.Finished = "failed", &earlier
	must(t, m.saveResult(t.Context(), &two))
	must(t, m.remove(t.Context(), two, "admin"))
	must(t, m.cleanup(t.Context()))
	last, err := m.LatestOutcome(t.Context())
	must(t, err)
	if last == nil || last.ID != two.ID || last.Status != "failed" || !last.FinishedAt.Equal(earlier) || last.Sequence <= first.Sequence {
		t.Fatalf("incorrect persisted outcome after deletion/clock rollback: %+v", last)
	}
}

type inventoryAdmin struct{}

func (inventoryAdmin) AuthenticateAdmin(*http.Request) (httpapi.Principal, error) {
	return httpapi.Principal{SessionID: "inventory-admin"}, nil
}

func TestInventoryReadableAndRemovableAfterPartialRegistrationFailure(t *testing.T) {
	m := fixture(t)
	b, err := m.start(t.Context(), "manual", false)
	must(t, err)
	must(t, m.finish(t.Context(), &b, []byte(testPhrase), nil))
	m.ready.Store(false)
	server, err := httpapi.New(httpapi.Options{Log: slog.New(slog.DiscardHandler), AdminAuth: inventoryAdmin{}, AgentAuth: noAgentAuth{}, Ready: m.DB.PingContext, Modules: []httpapi.Module{m}})
	must(t, err)
	request := func(method, path string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		server.ServeHTTP(w, httptest.NewRequest(method, httpapi.Prefix+path, nil))
		if w.Code != want {
			t.Fatalf("%s %s: got %d, want %d (%s)", method, path, w.Code, want, w.Body)
		}
	}
	m.gate.Lock() // first reconciliation is currently in progress
	request("GET", "/backups", 200)
	request("GET", "/backup-schedule", 200)
	request("DELETE", "/backups/"+b.ID, 409)
	m.gate.Unlock()

	const blockedID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	blocked := filepath.Join(m.Dir, backupName(blockedID))
	must(t, os.WriteFile(blocked, []byte("unregistered"), 0o600))
	sqlExec(t, m.DB, `CREATE TRIGGER refuse_archive BEFORE INSERT ON backups WHEN NEW.id='`+blockedID+`' BEGIN SELECT RAISE(FAIL,'simulated archive registration failure'); END`)
	ctx, cancel := context.WithCancel(t.Context())
	finished := make(chan error, 1)
	go func() { finished <- m.Run(ctx) }()
	defer func() { cancel(); must(t, <-finished) }()
	deadline := time.Now().Add(2 * time.Second)
	for m.failure.Load() == nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if m.failure.Load() == nil || m.ready.Load() {
		t.Fatal("reconciliation did not enter degraded mode")
	}
	m.gate.Lock() // wait for the failed reconciliation to release its gate
	m.gate.Unlock()
	request("GET", "/backups", 200)
	request("GET", "/backup-schedule", 200)
	request("DELETE", "/backups/"+b.ID, 204)
	if _, err := os.Stat(filepath.Join(m.Dir, b.FileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("delete did not remove registered archive: %v", err)
	}
	_, err = os.Stat(blocked)
	must(t, err)
}
