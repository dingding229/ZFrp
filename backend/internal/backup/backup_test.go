package backup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/settings"
	"github.com/dingding229/ZFrp/backend/internal/store"
	"github.com/dingding229/ZFrp/backend/internal/version"
)

const testPhrase = "test backup passphrase"

type memoryAudit struct{}

func (memoryAudit) Record(context.Context, store.Querier, auth.AuditEntry) error { return nil }

type auditFunc func(context.Context, store.Querier, auth.AuditEntry) error

func (fn auditFunc) Record(ctx context.Context, q store.Querier, e auth.AuditEntry) error {
	return fn(ctx, q, e)
}

type confirmFunc func(http.ResponseWriter, *http.Request, string, string, string, string, string) error

func (fn confirmFunc) ConfirmSensitiveOperation(w http.ResponseWriter, r *http.Request, password, code, action, passwordField, codeField string) error {
	return fn(w, r, password, code, action, passwordField, codeField)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T) *Module {
	t.Helper()
	d := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(d, dbName))
	must(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Migrate(t.Context())
	must(t, err)
	k, err := secret.LoadOrCreateKey(filepath.Join(d, keyName), true)
	must(t, err)
	b, err := secret.NewBox(k)
	must(t, err)
	m := New(Deps{DataDir: d, Dir: filepath.Join(d, "backups"), DB: db, Secrets: b, KeyPath: filepath.Join(d, keyName), Audit: memoryAudit{}, Restart: func() {}, RestoreHooks: testRestoreHooks()})
	m.ready.Store(true)
	return m
}

func sqlExec(t *testing.T, db *store.DB, query string, args ...any) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), query, args...)
	must(t, err)
}
func scalar[T comparable](t *testing.T, db *store.DB, q string, want T) {
	t.Helper()
	var got T
	must(t, db.QueryRowContext(t.Context(), q).Scan(&got))
	if got != want {
		t.Fatalf("%s: got %v, want %v", q, got, want)
	}
}

func portable(t *testing.T, m *Module) []byte {
	t.Helper()
	b, err := m.start(t.Context(), "manual", true)
	must(t, err)
	must(t, m.finish(t.Context(), &b, []byte(testPhrase), nil))
	archive, err := os.ReadFile(filepath.Join(m.Dir, b.FileName))
	must(t, err)
	if int64(len(archive)) != b.Size || b.Size <= 0 || len(b.SHA256) != 64 {
		t.Fatal(b)
	}
	return archive
}

func TestPortableRestoreAndLocalUndo(t *testing.T) {
	src, dst := fixture(t), fixture(t)
	sqlExec(t, src.DB, `INSERT INTO settings VALUES ('from-source','1',1)`)
	sqlExec(t, dst.DB, `INSERT INTO settings VALUES ('from-destination','2',1)`)
	sqlExec(t, src.DB, `INSERT INTO admin (id,username,password_hash,password_changed_at,created_at,updated_at) VALUES (1,'restored-admin','hash-from-backup',1,1,1)`)
	sqlExec(t, src.DB, `INSERT INTO admin_recovery_codes (code_hash) VALUES (x'feed')`)
	sqlExec(t, dst.DB, `INSERT INTO admin (id,username,password_hash,password_changed_at,created_at,updated_at) VALUES (1,'current-admin','hash-before-restore',1,1,1)`)
	sqlExec(t, dst.DB, `INSERT INTO sessions (id,token_hash,created_at,last_seen_at,expires_at) VALUES ('current-login',x'03',1,1,2)`)
	sqlExec(t, src.DB, `INSERT INTO sessions (id,token_hash,created_at,last_seen_at,expires_at) VALUES ('previous-login',x'02',1,1,2)`)
	sqlExec(t, src.DB, `INSERT INTO nodes (id,name,role,created_at,updated_at) VALUES ('node','device','frps',1,1)`)
	sqlExec(t, src.DB, `INSERT INTO node_credentials (id,node_id,secret_hash,status,created_at,rotation_id) VALUES ('a','node',x'1234','active',1,NULL),('b','node',x'5678','pending',1,'c2')`)
	sqlExec(t, src.DB, `INSERT INTO instances (id,node_id,kind,name,desired_version,latest_seq,latest_revision,created_at,updated_at) VALUES ('i','node','frps','server','0.72.1',91,12,1,1)`)
	sqlExec(t, src.DB, `INSERT INTO node_commands (id,node_id,type,payload_enc,status,created_at,expires_at) VALUES ('c1','node','instance.apply',x'01','pending',1,2),('c2','node','credential.rotate',x'02','sent',1,2),('c3','node','instance.apply',x'03','succeeded',1,2)`)
	sqlExec(t, src.DB, `INSERT INTO frps_servers (id,public_host,bind_port,auth_token_enc,created_at,updated_at) VALUES ('i','example.test',7000,x'01',1,1)`)
	sqlExec(t, src.DB, `INSERT INTO traffic_streams (frps_id,stream_id,last_sequence,retired_at,updated_at) VALUES ('i','old-stream',419,2,2),('i','current-stream',77,NULL,3)`)
	sqlExec(t, src.DB, `INSERT INTO traffic_cursors (frps_id, proxy_name, epoch, server_day, last_in, last_out, sampled_at) VALUES ('i','test-proxy','test-epoch','2026-01-01',128,512,3)`)
	sqlExec(t, src.DB, `INSERT INTO enrollments (id,code_hash,node_name,role,expires_at,created_at) VALUES ('issued',x'02','new','frps',2,1)`)
	sqlExec(t, src.DB, `INSERT INTO backup_schedule (id,enabled,time_of_day,interval_days,keep_count,passphrase_enc,updated_at) VALUES (1,1,'02:00',1,2,?,1)`, src.Secrets.Seal(scheduleContext, []byte(testPhrase)))
	oldKey, err := secret.LoadOrCreateKey(dst.KeyPath, false)
	must(t, err)
	must(t, dst.stage(t.Context(), bytes.NewReader(portable(t, src)), []byte(testPhrase)))
	scalar(t, dst.DB, `SELECT value FROM settings WHERE key='from-destination'`, "2")
	must(t, dst.DB.Close())
	must(t, ApplyPending(dst.DataDir))
	db, err := store.Open(t.Context(), filepath.Join(dst.DataDir, dbName))
	must(t, err)
	defer db.Close()
	dst.DB = db
	scalar(t, db, `SELECT value FROM settings WHERE key='from-source'`, "1")
	scalar(t, db, `SELECT count(*) FROM sessions`, 0)
	scalar(t, db, `SELECT password_hash FROM admin WHERE id=1`, "hash-from-backup")
	scalar(t, db, `SELECT hex(code_hash) FROM admin_recovery_codes WHERE used_at IS NULL`, "FEED")
	scalar(t, db, `SELECT count(*) FROM enrollments`, 0)
	scalar(t, db, `SELECT count(*) FROM node_commands WHERE status='expired' AND finished_at IS NOT NULL`, 2)
	scalar(t, db, `SELECT status FROM node_commands WHERE id='c3'`, "succeeded")
	scalar(t, db, `SELECT hex(secret_hash) FROM node_credentials WHERE status='active'`, "1234")
	scalar(t, db, `SELECT count(*) FROM node_credentials WHERE status='revoked' AND revoked_at IS NOT NULL`, 1)
	scalar(t, db, `SELECT c.status||':'||p.status||':'||(c.finished_at=p.revoked_at) FROM node_credentials p JOIN node_commands c ON c.id=p.rotation_id`, "expired:revoked:1")
	scalar(t, db, `SELECT stream_id||':'||last_sequence FROM traffic_streams WHERE frps_id='i' AND retired_at IS NULL`, "current-stream:77")
	scalar(t, db, `SELECT last_sequence||':'||retired_at FROM traffic_streams WHERE frps_id='i' AND stream_id='old-stream'`, "419:2")
	scalar(t, db, `SELECT epoch||':'||last_in||':'||last_out FROM traffic_cursors WHERE frps_id='i'`, "test-epoch:128:512")
	if _, err := db.ExecContext(t.Context(), `INSERT INTO traffic_streams (frps_id,stream_id,last_sequence,updated_at) VALUES ('i','another-current',0,4)`); err == nil {
		t.Fatal("restored database permitted two current streams")
	}
	scalar(t, db, `SELECT latest_seq FROM instances WHERE id='i'`, 91)
	scalar(t, db, `SELECT latest_revision FROM instances WHERE id='i'`, 12)
	newKey, err := secret.LoadOrCreateKey(dst.KeyPath, false)
	must(t, err)
	srcKey, err := secret.LoadOrCreateKey(src.KeyPath, false)
	must(t, err)
	if !bytes.Equal(newKey, srcKey) || bytes.Equal(newKey, oldKey) {
		t.Fatal("key not replaced")
	}
	box, err := secret.NewBox(newKey)
	must(t, err)
	_, enc, err := getSchedule(t.Context(), db)
	must(t, err)
	phrase, err := box.Open(scheduleContext, enc)
	must(t, err)
	if string(phrase) != testPhrase {
		t.Fatal("restored key does not open protected field")
	}
	var safety string
	must(t, db.QueryRow(`SELECT file_name FROM backups WHERE trigger='pre_restore' AND status='succeeded'`).Scan(&safety))
	undo, err := os.ReadFile(filepath.Join(dst.Dir, safety))
	must(t, err)
	must(t, dst.stage(t.Context(), bytes.NewReader(undo), nil))
	must(t, db.Close())
	must(t, ApplyPending(dst.DataDir))
	rolledBack, err := store.Open(t.Context(), filepath.Join(dst.DataDir, dbName))
	must(t, err)
	defer rolledBack.Close()
	scalar(t, rolledBack, `SELECT value FROM settings WHERE key='from-destination'`, "2")
	scalar(t, rolledBack, `SELECT count(*) FROM sessions`, 0)
	rolledKey, err := secret.LoadOrCreateKey(dst.KeyPath, false)
	must(t, err)
	if !bytes.Equal(rolledKey, oldKey) {
		t.Fatal("local safety copy did not restore previous key")
	}
}

func TestRejectInvalidBeforeSafetyCopy(t *testing.T) {
	src, dst := fixture(t), fixture(t)
	sqlExec(t, dst.DB, `INSERT INTO settings VALUES ('untouched','1',1)`)
	good := portable(t, src)
	mutate := func(at int) []byte { x := bytes.Clone(good); x[at] ^= 1; return x }
	newerFormat := bytes.Clone(good)
	newerFormat[8]++
	differentSchema := fixture(t)
	sqlExec(t, differentSchema.DB, `CREATE TABLE unrecognized_table (id INTEGER PRIMARY KEY)`)
	withFutureMigration := fixture(t)
	sqlExec(t, withFutureMigration.DB, `INSERT INTO schema_migrations (version,name,checksum,applied_at) VALUES (999999,'future','future',1)`)
	for _, tc := range []struct {
		name string
		file []byte
		pass string
	}{
		{"wrong-password", good, "wrong password"}, {"truncated-header", good[:10], testPhrase},
		{"truncated-last-frame", good[:len(good)-1], testPhrase}, {"corrupt-db-frame", mutate(len(good) / 2), testPhrase},
		{"trailing-byte", append(bytes.Clone(good), 0), testPhrase}, {"future-format", newerFormat, testPhrase},
		{"future-migration", portable(t, withFutureMigration), testPhrase},
		{"unknown-schema", portable(t, differentSchema), testPhrase},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := dst.stage(t.Context(), bytes.NewReader(tc.file), []byte(tc.pass)); !errors.Is(err, errInvalidBackup) {
				t.Fatalf("wanted invalid backup: %v", err)
			}
			scalar(t, dst.DB, `SELECT value FROM settings WHERE key='untouched'`, "1")
			scalar(t, dst.DB, `SELECT count(*) FROM backups`, 0)
			if _, err := os.Stat(filepath.Join(dst.DataDir, pendingDir)); !os.IsNotExist(err) {
				t.Fatal(err)
			}
			files, err := os.ReadDir(dst.DataDir)
			must(t, err)
			for _, f := range files {
				if strings.HasPrefix(f.Name(), stagePrefix) {
					t.Fatalf("plaintext staging data was retained: %s", f.Name())
				}
			}
		})
	}
}

func upload(t *testing.T, archive []byte, password, code string) *http.Request {
	t.Helper()
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	must(t, w.WriteField("admin_password", password))
	if code != "" {
		must(t, w.WriteField("totp_code", code))
	}
	must(t, w.WriteField("passphrase", testPhrase))
	p, err := w.CreateFormFile("file", "../../should-not-be-used")
	must(t, err)
	_, err = p.Write(archive)
	must(t, err)
	must(t, w.Close())
	r := httptest.NewRequest("POST", "/backups/restore", &b)
	r.Header.Set("Content-Type", w.FormDataContentType())
	return r
}

func TestRestoreAuthorizationAndWarning(t *testing.T) {
	src, dst := fixture(t), fixture(t)
	archive := portable(t, src)
	w := httptest.NewRecorder()
	if got := apierr.From(dst.restore(w, upload(t, archive, "current-password", ""))).Status; got != 501 {
		t.Fatalf("without confirmer: %d", got)
	}
	var audited []auth.AuditEntry
	dst.Audit = auditFunc(func(_ context.Context, _ store.Querier, e auth.AuditEntry) error {
		audited = append(audited, e)
		return nil
	})
	validation := func(field, code string) error { return apierr.Validation(apierr.FieldError{Field: field, Code: code}) }
	dst.SensitiveOperationConfirmer = confirmFunc(func(_ http.ResponseWriter, _ *http.Request, password, code, action, passwordField, codeField string) error {
		if action != "backup.restore" || passwordField != "admin_password" || codeField != "totp_code" {
			t.Fatalf("wrong confirmation purpose or fields: %q %q %q", action, passwordField, codeField)
		}
		if password != "current-password" {
			return validation(passwordField, "invalid_credentials")
		}
		if code == "" {
			return validation(codeField, "totp_required")
		}
		if code != "test-recovery-code" {
			return validation(codeField, "invalid_totp")
		}
		return nil
	})
	restart := false
	dst.Restart = func() { restart = true }
	for _, tc := range []struct{ password, code, field, errCode string }{
		{"wrong", "test-recovery-code", "admin_password", "invalid_credentials"},
		{"current-password", "", "totp_code", "totp_required"},
		{"current-password", "wrong", "totp_code", "invalid_totp"},
		{"", "test-recovery-code", "admin_password", "required"},
	} {
		err := dst.restore(w, upload(t, archive, tc.password, tc.code))
		if err == nil {
			t.Fatal("restore did not reject invalid confirmation")
		}
		e := apierr.From(err)
		if e.Status != 422 || len(e.Fields) != 1 || e.Fields[0].Field != tc.field || e.Fields[0].Code != tc.errCode {
			t.Fatalf("incorrect confirmation error: %+v", e)
		}
	}
	scalar(t, dst.DB, `SELECT count(*) FROM backups`, 0)
	if restart {
		t.Fatal("restart requested after refused confirmation")
	}
	r := upload(t, nil, "current-password", "test-recovery-code")
	r.ContentLength = maxBackupLen + 1
	if got := apierr.From(dst.restore(w, r)).Status; got != 413 {
		t.Fatalf("oversize: %d", got)
	}
	must(t, dst.restore(w, upload(t, archive, "current-password", "test-recovery-code")))
	if !restart || w.Code != 202 || !strings.Contains(w.Body.String(), credentialWarning) || !strings.Contains(w.Body.String(), accountWarning) {
		t.Fatalf("unexpected response: %d %s", w.Code, w.Body)
	}
	if len(audited) != 2 {
		t.Fatalf("expected restore to be audited in live and candidate database: %+v", audited)
	}
	for _, entry := range audited {
		if entry.Action != "backup.restore" || entry.Failed || entry.Actor != "admin" || len(entry.Detail) != 0 {
			t.Fatalf("unexpected audit: %+v", entry)
		}
	}
	files, err := os.ReadDir(dst.DataDir)
	must(t, err)
	for _, f := range files {
		if strings.HasPrefix(f.Name(), ".restore-upload-") {
			t.Fatal("retained upload")
		}
	}
}

func TestRestoreDelegatesOptionalSecondFactor(t *testing.T) {
	m := fixture(t)
	archive := portable(t, m)
	called := false
	m.SensitiveOperationConfirmer = confirmFunc(func(_ http.ResponseWriter, _ *http.Request, password, code, action, passwordField, codeField string) error {
		called = true
		if password != "current-password" || code != "" {
			t.Fatal("wrong confirmation inputs")
		}
		return nil // auth accepts password only when two-factor is disabled
	})
	hooks := m.RestoreHooks
	m.RestoreHooks = RestoreHooks{}
	if got := apierr.From(m.restore(httptest.NewRecorder(), upload(t, archive, "current-password", ""))).Status; got != 501 || called {
		t.Fatalf("unwired hooks should reject restore before confirmation: %d", got)
	}
	m.RestoreHooks = hooks
	w := httptest.NewRecorder()
	must(t, m.restore(w, upload(t, archive, "current-password", "")))
	if !called || w.Code != 202 {
		t.Fatalf("password-only restore was not delegated: %d", w.Code)
	}
}

func TestPreMigrationUsesLocalKey(t *testing.T) {
	m := fixture(t)
	b, err := m.CreatePreMigration(t.Context())
	must(t, err)
	if b.Status != "succeeded" || b.Trigger != "pre_migration" {
		t.Fatal(b)
	}
	archive, err := os.ReadFile(filepath.Join(m.Dir, b.FileName))
	must(t, err)
	k, err := secret.LoadOrCreateKey(m.KeyPath, false)
	must(t, err)
	if _, _, err := decode(bytes.NewReader(archive), io.Discard, nil, bytes.Repeat([]byte{7}, 32)); !errors.Is(err, errInvalidBackup) {
		t.Fatal(err)
	}
	embedded, producer, err := decode(bytes.NewReader(archive), io.Discard, nil, k)
	must(t, err)
	if !bytes.Equal(embedded, k) || producer != version.Version {
		t.Fatal("local backup content mismatched")
	}
}

func TestCrashCutProcess(t *testing.T) {
	point := os.Getenv("ZFRP_TEST_RESTORE_CUT")
	if point == "" {
		return
	}
	dir := os.Getenv("ZFRP_TEST_RESTORE_DIR")
	cut := func(p string) error {
		if p == point {
			os.Exit(79)
		}
		return nil
	}
	if strings.HasPrefix(point, "publish:") {
		point = strings.TrimPrefix(point, "publish:")
		must(t, publishRestore(dir, filepath.Join(dir, stagePrefix+"fixture"), cut))
	} else {
		must(t, applyPending(dir, cut))
	}
	t.Fatal("failpoint not reached")
}

func TestRestoreCrashRecovery(t *testing.T) {
	for _, point := range []string{"publish:stage-synced", "publish:published", "publish:publication-synced", "previous-synced", "remove-wal", "remove-shm", "remove-journal", "sidecars-synced", "link-" + dbName, "replace-" + dbName, "link-" + keyName, "replace-" + keyName, "pair-synced", "retired", "retirement-synced", "retired-removed"} {
		t.Run(point, func(t *testing.T) {
			dir := t.TempDir()
			stage := filepath.Join(dir, stagePrefix+"fixture")
			must(t, os.Mkdir(stage, 0o700))
			// Use structurally valid SQLite and master key files so the restarted
			// process proves it can actually open the expected pair.
			for where, value := range map[string]string{dir: "old", stage: "new"} {
				db, err := store.Open(t.Context(), filepath.Join(where, dbName))
				must(t, err)
				sqlExec(t, db, `CREATE TABLE evidence (value TEXT NOT NULL)`)
				sqlExec(t, db, `INSERT INTO evidence VALUES (?)`, value)
				must(t, db.Close())
				must(t, os.Chmod(filepath.Join(where, dbName), 0o600))
				must(t, writeKey(filepath.Join(where, keyName), bytes.Repeat([]byte{value[0]}, 32)))
			}
			if !strings.HasPrefix(point, "publish:") {
				must(t, publishRestore(dir, stage, nil))
				for _, suffix := range []string{"-wal", "-shm", "-journal"} {
					must(t, os.WriteFile(filepath.Join(dir, dbName+suffix), []byte("old sidecar"), 0o600))
				}
			}
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCrashCutProcess$")
			cmd.Env = append(os.Environ(), "ZFRP_TEST_RESTORE_CUT="+point, "ZFRP_TEST_RESTORE_DIR="+dir)
			out, err := cmd.CombinedOutput()
			var exited *exec.ExitError
			if !errors.As(err, &exited) || exited.ExitCode() != 79 {
				t.Fatalf("not interrupted at %s: %v\n%s", point, err, out)
			}
			must(t, ApplyPending(dir))
			must(t, ApplyPending(dir))
			want := "new"
			if point == "publish:stage-synced" {
				want = "old"
			}
			k, err := secret.LoadOrCreateKey(filepath.Join(dir, keyName), false)
			must(t, err)
			if !bytes.Equal(k, bytes.Repeat([]byte{want[0]}, 32)) {
				t.Fatal("mixed database/key pair")
			}
			db, err := store.Open(t.Context(), filepath.Join(dir, dbName))
			must(t, err)
			defer db.Close()
			scalar(t, db, `SELECT value FROM evidence`, want)
			for _, p := range []string{stage, filepath.Join(dir, pendingDir), filepath.Join(dir, retiredDir)} {
				if _, err := os.Stat(p); !os.IsNotExist(err) {
					t.Fatalf("journal residue %s: %v", p, err)
				}
			}
		})
	}
}

func TestScheduleDSTAndInterval(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	must(t, err)
	prior := time.Date(2024, 3, 9, 2, 20, 0, 0, loc)
	s := schedule{Enabled: true, TimeOfDay: "02:20", IntervalDays: 1, LastRunAt: &prior}
	if due(s, time.Date(2024, 3, 10, 1, 59, 0, 0, loc)) || !due(s, time.Date(2024, 3, 10, 3, 0, 0, 0, loc)) {
		t.Fatal("DST spring-forward behavior")
	}
	run := time.Date(2024, 11, 3, 1, 30, 0, 0, loc)
	s.TimeOfDay = "01:30"
	s.LastRunAt = &run
	if due(s, run.Add(time.Hour)) {
		t.Fatal("repeated wall hour must not run twice")
	}
}

type fixedSettings struct{}

func (fixedSettings) Get(context.Context) (settings.Settings, error) {
	return settings.Settings{Timezone: "UTC"}, nil
}

func TestScheduledBackupEncryptionAndRetention(t *testing.T) {
	m := fixture(t)
	m.Settings = fixedSettings{}
	request := func(json string) *http.Request {
		return httptest.NewRequest("PUT", "/backup-schedule", strings.NewReader(json))
	}
	settingsJSON := `{"enabled":true,"time_of_day":"02:00","interval_days":1,"keep_count":1`
	if err := m.putSchedule(httptest.NewRecorder(), request(settingsJSON+`}`)); apierr.From(err).Status != 422 {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	must(t, m.putSchedule(w, request(settingsJSON+`,"passphrase":"`+testPhrase+`"}`)))
	if strings.Contains(w.Body.String(), testPhrase) || !strings.Contains(w.Body.String(), `"has_passphrase":true`) {
		t.Fatal("schedule response exposed or failed to set credential")
	}
	day := time.Date(2024, 1, 1, 2, 0, 0, 0, time.UTC)
	must(t, m.tick(t.Context(), day.Add(-time.Minute)))
	scalar(t, m.DB, `SELECT count(*) FROM backups`, 0)
	must(t, m.tick(t.Context(), day))
	must(t, m.tick(t.Context(), day.Add(time.Minute)))
	scalar(t, m.DB, `SELECT count(*) FROM backups WHERE trigger='scheduled' AND status='succeeded'`, 1)
	var first string
	must(t, m.DB.QueryRow(`SELECT file_name FROM backups`).Scan(&first))
	must(t, m.tick(t.Context(), day.AddDate(0, 0, 1)))
	scalar(t, m.DB, `SELECT count(*) FROM backups WHERE trigger='scheduled' AND status='succeeded'`, 1)
	if _, err := os.Stat(filepath.Join(m.Dir, first)); !os.IsNotExist(err) {
		t.Fatal("old scheduled archive was not removed", err)
	}
}

func TestInvalidateRestoreStateRollsBackAsOneUnit(t *testing.T) {
	m := fixture(t)
	sqlExec(t, m.DB, `INSERT INTO nodes (id,name,role,created_at,updated_at) VALUES ('node','device','frps',1,1)`)
	if _, err := m.DB.ExecContext(t.Context(), `INSERT INTO node_credentials (id,node_id,secret_hash,status,created_at) VALUES ('pending','node',x'01','pending',1)`); err == nil {
		t.Fatal("pending credential without rotation_id was accepted")
	}
	sqlExec(t, m.DB, `INSERT INTO node_commands (id,node_id,type,payload_enc,status,created_at,expires_at) VALUES ('rotate','node','credential.rotate',x'01','sent',1,2)`)
	sqlExec(t, m.DB, `INSERT INTO node_credentials (id,node_id,secret_hash,status,created_at,rotation_id) VALUES ('pending','node',x'01','pending',1,'rotate')`)
	sqlExec(t, m.DB, `INSERT INTO sessions (id,token_hash,created_at,last_seen_at,expires_at) VALUES ('old',x'02',1,1,2)`)
	// Fail late enough that credential revocation, command expiration and
	// session invalidation must all be rolled back (not independent commits).
	sqlExec(t, m.DB, `INSERT INTO enrollments (id,code_hash,node_name,role,expires_at,created_at) VALUES ('issued',x'02','new','frps',2,1)`)
	sqlExec(t, m.DB, `CREATE TRIGGER fail_restore BEFORE DELETE ON enrollments BEGIN SELECT RAISE(ABORT, 'injected'); END`)
	if err := invalidateRestoreState(t.Context(), m.DB, 10); err == nil || !strings.Contains(err.Error(), "injected") {
		t.Fatalf("expected injected failure: %v", err)
	}
	scalar(t, m.DB, `SELECT status FROM node_credentials WHERE id='pending'`, "pending")
	scalar(t, m.DB, `SELECT status FROM node_commands WHERE id='rotate'`, "sent")
	scalar(t, m.DB, `SELECT count(*) FROM sessions`, 1)
}

func TestRejectPreContractMigrationChecksums(t *testing.T) {
	// Previous (pre-release) receipts are incompatible: the new migration
	// body reuses each number. An old archive must not be silently upgraded.
	for _, tc := range []struct {
		id       int
		checksum string
	}{
		{2, "16024d1166f17d8a94b9a3138d8f0d3eea82a0914246b6eb5dd1967c998e624e"},
		{5, "0b6e42314cf0c94eb3ed042fad6d26f32ed53474fec2ba679b11ad89b24fbeb0"},
	} {
		t.Run(strconv.Itoa(tc.id), func(t *testing.T) {
			src, dst := fixture(t), fixture(t)
			sqlExec(t, src.DB, `UPDATE schema_migrations SET checksum=? WHERE version=?`, tc.checksum, tc.id)
			if err := dst.stage(t.Context(), bytes.NewReader(portable(t, src)), []byte(testPhrase)); !errors.Is(err, errInvalidBackup) {
				t.Fatalf("old receipt was not rejected: %v", err)
			}
			scalar(t, dst.DB, `SELECT count(*) FROM backups`, 0)
			if _, err := os.Stat(filepath.Join(dst.DataDir, pendingDir)); !os.IsNotExist(err) {
				t.Fatal(err)
			}
		})
	}
}

func TestRestoreHooksSeeCandidateAndRunInOrder(t *testing.T) {
	src, dst := fixture(t), fixture(t)
	sqlExec(t, src.DB, `INSERT INTO settings VALUES ('origin','"candidate"',1)`)
	sqlExec(t, dst.DB, `INSERT INTO settings VALUES ('origin','"live"',1)`)
	sqlExec(t, src.DB, `INSERT INTO nodes (id,name,role,created_at,updated_at) VALUES ('node','device','frps',1,1)`)
	sqlExec(t, src.DB, `INSERT INTO node_commands (id,node_id,type,payload_enc,status,created_at,expires_at) VALUES ('rotate','node','credential.rotate',x'01','sent',1,2)`)
	sqlExec(t, src.DB, `INSERT INTO node_credentials (id,node_id,secret_hash,status,created_at,rotation_id) VALUES ('pending','node',x'01','pending',1,'rotate')`)
	var order []int
	dst.RestoreHooks = RestoreHooks{
		Instance: func(ctx context.Context, q store.Querier) error {
			order = append(order, 1)
			var value, status, credential string
			must(t, q.QueryRowContext(ctx, `SELECT value,(SELECT status FROM node_commands WHERE id='rotate'),(SELECT status FROM node_credentials WHERE id='pending') FROM settings WHERE key='origin'`).Scan(&value, &status, &credential))
			if value != `"candidate"` || status != "expired" || credential != "revoked" {
				t.Fatalf("hook saw wrong state: %s %s %s", value, status, credential)
			}
			_, err := q.ExecContext(ctx, `UPDATE settings SET value='"first hook"' WHERE key='origin'`)
			return err
		},
		Release: func(ctx context.Context, q store.Querier) error {
			order = append(order, 2)
			var value string
			must(t, q.QueryRowContext(ctx, `SELECT value FROM settings WHERE key='origin'`).Scan(&value))
			if value != `"first hook"` {
				t.Fatal("second hook could not see the first hook write")
			}
			_, err := q.ExecContext(ctx, `UPDATE settings SET value='"second hook"' WHERE key='origin'`)
			return err
		},
		Alert: func(ctx context.Context, q store.Querier) error {
			order = append(order, 3)
			_, err := q.ExecContext(ctx, `UPDATE settings SET value='"third hook"' WHERE key='origin' AND value='"second hook"'`)
			return err
		},
	}
	must(t, dst.stage(t.Context(), bytes.NewReader(portable(t, src)), []byte(testPhrase)))
	if len(order) != 3 || order[0] != 1 || order[1] != 2 || order[2] != 3 {
		t.Fatalf("incorrect hook order %v", order)
	}
	scalar(t, dst.DB, `SELECT value FROM settings WHERE key='origin'`, `"live"`)
	must(t, dst.DB.Close())
	must(t, ApplyPending(dst.DataDir))
	db, err := store.Open(t.Context(), filepath.Join(dst.DataDir, dbName))
	must(t, err)
	defer db.Close()
	scalar(t, db, `SELECT value FROM settings WHERE key='origin'`, `"third hook"`)
}

func TestRestoreHookFailureRollsBackAndPreventsPublication(t *testing.T) {
	src, dst := fixture(t), fixture(t)
	sqlExec(t, src.DB, `INSERT INTO settings VALUES ('hook','"before"',1)`)
	sqlExec(t, src.DB, `INSERT INTO sessions (id,token_hash,created_at,last_seen_at,expires_at) VALUES ('old',x'02',1,1,2)`)
	failed := errors.New("module reconciliation failed")
	hooks := []RestoreHook{
		func(ctx context.Context, q store.Querier) error {
			_, err := q.ExecContext(ctx, `UPDATE settings SET value='"dirty"' WHERE key='hook'`)
			return err
		},
		func(context.Context, store.Querier) error { return failed },
		func(context.Context, store.Querier) error { t.Fatal("hook continued after failure"); return nil },
	}
	if err := invalidateRestoreState(t.Context(), src.DB, 1, hooks...); !errors.Is(err, failed) {
		t.Fatalf("wrong hook failure: %v", err)
	}
	scalar(t, src.DB, `SELECT value FROM settings WHERE key='hook'`, `"before"`)
	scalar(t, src.DB, `SELECT count(*) FROM sessions`, 1)
	dst.RestoreHooks = RestoreHooks{Instance: hooks[0], Release: hooks[1], Alert: hooks[2]}
	if err := dst.stage(t.Context(), bytes.NewReader(portable(t, src)), []byte(testPhrase)); !errors.Is(err, failed) {
		t.Fatalf("restore failure was not propagated: %v", err)
	}
	scalar(t, dst.DB, `SELECT count(*) FROM backups`, 0)
	if _, err := os.Stat(filepath.Join(dst.DataDir, pendingDir)); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestBackupTerminalEventsReflectPersistedRecords(t *testing.T) {
	m := fixture(t)
	m.Bus = events.NewBus()
	m.Settings = fixedSettings{}
	sub := m.Bus.Subscribe(8)
	defer sub.Close()
	next := func(id, status string) {
		t.Helper()
		select {
		case event := <-sub.C:
			if !validID(event.EntityID) || id != "" && event.EntityID != id || event.Topic != events.BackupChanged {
				t.Fatalf("wrong event identification: %+v", event)
			}
			if status == "" {
				if event.Data != nil {
					t.Fatalf("unexpected nonterminal payload: %+v", event)
				}
				return
			}
			data, ok := event.Data.(map[string]any)
			if !ok || len(data) != 1 || data["status"] != status {
				t.Fatalf("unexpected terminal payload: %+v", event)
			}
			b, err := m.find(t.Context(), event.EntityID)
			must(t, err)
			if b.Status != status || b.Finished == nil {
				t.Fatalf("terminal event without a committed record: %+v", b)
			}
		default:
			t.Fatal("missing backup event")
		}
	}
	succeeded, err := m.start(t.Context(), "manual", true)
	must(t, err)
	next(succeeded.ID, "")
	must(t, m.finish(t.Context(), &succeeded, []byte(testPhrase), nil))
	next(succeeded.ID, "succeeded")
	failed, err := m.start(t.Context(), "manual", true)
	must(t, err)
	next(failed.ID, "")
	key := m.KeyPath
	m.KeyPath = filepath.Join(m.DataDir, "nonexistent-key")
	if err := m.finish(t.Context(), &failed, []byte(testPhrase), nil); err == nil {
		t.Fatal("expected a failed backup")
	}
	m.KeyPath = key
	next(failed.ID, "failed")
	interrupted, err := m.start(t.Context(), "manual", true)
	must(t, err)
	next(interrupted.ID, "")
	must(t, m.cleanup(t.Context()))
	next(interrupted.ID, "failed")
	must(t, m.cleanup(t.Context()))
	select {
	case e := <-sub.C:
		t.Fatalf("cleanup duplicated a terminal result: %+v", e)
	default:
	}
	sqlExec(t, m.DB, `INSERT INTO backup_schedule (id,enabled,time_of_day,interval_days,keep_count,passphrase_enc,updated_at) VALUES (1,1,'02:00',1,2,x'ff',1)`)
	if err := m.tick(t.Context(), time.Date(2026, 1, 1, 2, 0, 0, 0, time.UTC)); err == nil {
		t.Fatal("invalid encrypted scheduled passphrase was accepted")
	}
	next("", "")
	next("", "failed")
}

func TestMissingRestoreHookRejectedBeforeReadingInputs(t *testing.T) {
	m := fixture(t)
	m.SensitiveOperationConfirmer = confirmFunc(func(http.ResponseWriter, *http.Request, string, string, string, string, string) error {
		t.Fatal("confirmation called with incomplete restore registry")
		return nil
	})
	for _, name := range []string{"instance", "release", "alert"} {
		t.Run(name, func(t *testing.T) {
			hooks := testRestoreHooks()
			switch name {
			case "instance":
				hooks.Instance = nil
			case "release":
				hooks.Release = nil
			case "alert":
				hooks.Alert = nil
			}
			m.RestoreHooks = hooks
			body := unreadRestoreInput{t}
			// Not even a valid multipart request: missing wiring wins before parsing.
			r := httptest.NewRequest("POST", "/backups/restore", body)
			got := apierr.From(m.restore(httptest.NewRecorder(), r))
			if got.Status != 501 || got.Message != "未接入恢复后处理："+name {
				t.Errorf("wrong online rejection: %+v", got)
			}
			archive := filepath.Join(m.DataDir, "nonexistent")
			err := RestoreOffline(t.Context(), m.DataDir, archive, body, hooks)
			if !errors.Is(err, errRestoreHooks) || err.Error() != "未接入恢复后处理："+name {
				t.Fatalf("wrong offline rejection: %v", err)
			}
			if _, err := os.Stat(filepath.Join(m.DataDir, ".lock")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("offline restore touched volume: %v", err)
			}
		})
	}
}

type unreadRestoreInput struct{ t *testing.T }

func (r unreadRestoreInput) Read([]byte) (int, error) {
	r.t.Fatal("restore read input before verifying wiring")
	return 0, io.EOF
}
