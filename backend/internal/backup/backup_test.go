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
	"strings"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/settings"
	"github.com/dingding229/ZFrp/backend/internal/store"
	"github.com/dingding229/ZFrp/backend/internal/version"
)

const testPhrase = "test backup passphrase"

type memoryAudit struct{}

func (memoryAudit) Record(context.Context, store.Querier, auth.AuditEntry) error { return nil }

type confirmFunc func(http.ResponseWriter, *http.Request, string) error

func (fn confirmFunc) ConfirmPassword(w http.ResponseWriter, r *http.Request, s string) error {
	return fn(w, r, s)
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
	m := New(Deps{DataDir: d, Dir: filepath.Join(d, "backups"), DB: db, Secrets: b, KeyPath: filepath.Join(d, keyName), Audit: memoryAudit{}, Restart: func() {}})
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
	sqlExec(t, src.DB, `INSERT INTO sessions (id,token_hash,created_at,last_seen_at,expires_at) VALUES ('previous-login',x'02',1,1,2)`)
	sqlExec(t, src.DB, `INSERT INTO nodes (id,name,role,created_at,updated_at) VALUES ('node','device','frps',1,1)`)
	sqlExec(t, src.DB, `INSERT INTO node_credentials (id,node_id,secret_hash,status,created_at) VALUES ('a','node',x'1234','active',1),('b','node',x'5678','pending',1)`)
	sqlExec(t, src.DB, `INSERT INTO instances (id,node_id,kind,name,desired_version,latest_seq,latest_revision,created_at,updated_at) VALUES ('i','node','frps','server','0.72.1',91,12,1,1)`)
	sqlExec(t, src.DB, `INSERT INTO node_commands (id,node_id,type,payload_enc,status,created_at,expires_at) VALUES ('c1','node','instance.apply',x'01','pending',1,2),('c2','node','instance.apply',x'02','sent',1,2),('c3','node','instance.apply',x'03','succeeded',1,2)`)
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
	scalar(t, db, `SELECT count(*) FROM enrollments`, 0)
	scalar(t, db, `SELECT count(*) FROM node_commands WHERE status='expired' AND finished_at IS NOT NULL`, 2)
	scalar(t, db, `SELECT status FROM node_commands WHERE id='c3'`, "succeeded")
	scalar(t, db, `SELECT hex(secret_hash) FROM node_credentials WHERE status='active'`, "1234")
	scalar(t, db, `SELECT count(*) FROM node_credentials WHERE status='revoked' AND revoked_at IS NOT NULL`, 1)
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
	futureRelease := func() []byte {
		old := version.Version
		defer func() { version.Version = old }()
		version.Version = "999999.0.0"
		return portable(t, src)
	}()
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
		{"future-release", futureRelease, testPhrase},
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

func upload(t *testing.T, archive []byte) *http.Request {
	t.Helper()
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	p, err := w.CreateFormFile("file", "../../should-not-be-used")
	must(t, err)
	_, err = p.Write(archive)
	must(t, err)
	must(t, w.WriteField("admin_password", "current-password"))
	must(t, w.WriteField("passphrase", testPhrase))
	must(t, w.Close())
	r := httptest.NewRequest("POST", "/backups/restore", &b)
	r.Header.Set("Content-Type", w.FormDataContentType())
	return r
}

func TestRestoreAuthorizationAndWarning(t *testing.T) {
	src, dst := fixture(t), fixture(t)
	archive := portable(t, src)
	w := httptest.NewRecorder()
	if got := apierr.From(dst.restore(w, upload(t, archive))).Status; got != 501 {
		t.Fatalf("without confirmer: %d", got)
	}
	refused := apierr.Unauthorized()
	dst.PasswordConfirmer = confirmFunc(func(http.ResponseWriter, *http.Request, string) error { return refused })
	if err := dst.restore(w, upload(t, archive)); err != refused {
		t.Fatalf("wrong password was not rejected: %v", err)
	}
	scalar(t, dst.DB, `SELECT count(*) FROM backups`, 0)
	r := upload(t, nil)
	r.ContentLength = maxBackupLen + 1
	if got := apierr.From(dst.restore(w, r)).Status; got != 413 {
		t.Fatalf("oversize: %d", got)
	}
	dst.PasswordConfirmer = confirmFunc(func(_ http.ResponseWriter, _ *http.Request, s string) error {
		if s != "current-password" {
			return refused
		}
		return nil
	})
	restart := false
	dst.Restart = func() { restart = true }
	must(t, dst.restore(w, upload(t, archive)))
	if !restart || w.Code != 202 || !strings.Contains(w.Body.String(), credentialWarning) {
		t.Fatalf("unexpected response: %d %s", w.Code, w.Body)
	}
	files, err := os.ReadDir(dst.DataDir)
	must(t, err)
	for _, f := range files {
		if strings.HasPrefix(f.Name(), ".restore-upload-") {
			t.Fatal("retained upload")
		}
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

func TestVersionOrdering(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		yes  bool
	}{
		{"dev", "dev", true}, {"0.1.0", "dev", false}, {"dev", "0.1.0", false},
		{"v0.2.0", "0.10.0", true}, {"0.10.0", "v0.2.0", false}, {"1.0.0", "1.0.0-rc.10", false},
		{"1.0.0-rc.2", "1.0.0-rc.10", true}, {"1.0.0-rc.10", "1.0.0-rc.2", false}, {"1.0.0-rc.02", "1.0.0", false},
		{"1.0.0+build.9", "1.0.0+build.1", true},
	} {
		if got := compatibleVersion(tt.a, tt.b); got != tt.yes {
			t.Errorf("%s into %s: %t", tt.a, tt.b, got)
		}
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
	for _, point := range []string{"publish:stage-synced", "publish:published", "publish:publication-synced", "remove-wal", "remove-shm", "remove-journal", "sidecars-synced", "link-" + dbName, "replace-" + dbName, "link-" + keyName, "replace-" + keyName, "pair-synced", "retired", "retirement-synced", "retired-removed"} {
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
