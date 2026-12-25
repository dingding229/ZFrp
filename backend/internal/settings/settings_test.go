package settings

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

type allowAuth struct{}

func (allowAuth) AuthenticateAdmin(*http.Request) (httpapi.Principal, error) {
	return httpapi.Principal{SessionID: "test"}, nil
}
func (allowAuth) AuthenticateAgent(*http.Request) (httpapi.Principal, error) {
	return httpapi.Principal{}, nil
}

func settingFixture(t *testing.T) (*Module, http.Handler) {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	m := New(Deps{DB: db, Log: log, Audit: auth.New(auth.Deps{DB: db, Log: log})})
	h, err := httpapi.New(httpapi.Options{Log: log, AdminAuth: allowAuth{}, AgentAuth: allowAuth{}, Ready: db.PingContext, Modules: []httpapi.Module{m}})
	if err != nil {
		t.Fatal(err)
	}
	return m, h
}

func settingsRequest(ctx context.Context, h http.Handler, method, jsonBody string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(ctx, method, "/api/v1/settings", strings.NewReader(jsonBody))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func requireStatus(t *testing.T, w *httptest.ResponseRecorder, status int) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("got %d want %d: %s", w.Code, status, w.Body.String())
	}
}

func TestSettingsPatchAndLocation(t *testing.T) {
	m, h := settingFixture(t)
	ctx := t.Context()
	loc, err := m.Location(ctx)
	if err != nil || loc != time.UTC {
		t.Fatalf("default location %v %v", loc, err)
	}
	w := settingsRequest(ctx, h, http.MethodGet, "")
	requireStatus(t, w, http.StatusOK)
	var initial Settings
	if err := json.Unmarshal(w.Body.Bytes(), &initial); err != nil || initial != defaults() {
		t.Fatalf("bad defaults: %+v %v", initial, err)
	}
	w = settingsRequest(ctx, h, http.MethodPatch, `{"timezone":"America/New_York","public_url":"https://panel.example:8443","frp_download_mirror":"https://cdn.example/frp","audit_retention_days":7}`)
	requireStatus(t, w, http.StatusOK)
	updated, err := m.Get(ctx)
	if err != nil || updated.AuditRetentionDays != 7 || updated.HourlyStatsDays != initial.HourlyStatsDays || updated.PublicURL != "https://panel.example:8443" || updated.FRPDownloadMirror != "https://cdn.example/frp" {
		t.Fatalf("bad persisted settings: %+v %v", updated, err)
	}
	loc, err = m.Location(ctx)
	if err != nil || loc.String() != "America/New_York" {
		t.Fatalf("unexpected location %v %v", loc, err)
	}
	var detail string
	if err := m.DB.QueryRowContext(ctx, `SELECT detail FROM audit_logs WHERE action = 'settings.update'`).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detail, "audit_retention_days") || strings.Contains(detail, "panel.example") || strings.Contains(detail, "cdn.example") {
		t.Fatal(detail)
	}
	for _, tc := range []struct {
		body   string
		status int
	}{
		{`{}`, 400}, {`null`, 400}, {`{"unknown":true}`, 400}, {`{"timezone":null}`, 422},
		{`{"timezone":"Local"}`, 422}, {`{"timezone":"invalid/TZ"}`, 422}, {`{"event_retention_days":1,"audit_retention_days":0}`, 422},
		{`{"hourly_stats_days":366}`, 422}, {`{"daily_stats_days":3651}`, 422}, {`{"audit_retention_days":3.5}`, 422},
		{`{"public_url":"https://user:password@panel.example"}`, 422}, {`{"public_url":"javascript:alert(1)"}`, 422},
		{`{"frp_download_mirror":"https://cdn.example/path?credential=secret"}`, 422},
	} {
		requireStatus(t, settingsRequest(ctx, h, http.MethodPatch, tc.body), tc.status)
		if current, err := m.Get(ctx); err != nil || current != updated {
			t.Fatalf("invalid patch mutated storage: %+v %v", current, err)
		}
	}
}

func TestAuditRetentionAndSettingsPatchRollback(t *testing.T) {
	m, h := settingFixture(t)
	ctx := t.Context()
	requireStatus(t, settingsRequest(ctx, h, http.MethodPatch, `{"audit_retention_days":7}`), http.StatusOK)
	now := time.Date(2026, 12, 22, 1, 2, 3, 0, time.UTC)
	if _, err := m.DB.ExecContext(ctx, `INSERT INTO audit_logs (id, actor, action, result, created_at) VALUES
		('old', 'system', 'test', 'success', ?), ('boundary', 'system', 'test', 'success', ?)`,
		store.Millis(now.AddDate(0, 0, -7).Add(-time.Millisecond)), store.Millis(now.AddDate(0, 0, -7))); err != nil {
		t.Fatal(err)
	}
	if err := m.pruneAudit(ctx, m.Audit.(auditPruner), now); err != nil {
		t.Fatal(err)
	}
	var remaining string
	if err := m.DB.QueryRowContext(ctx, `SELECT group_concat(id) FROM audit_logs WHERE action='test'`).Scan(&remaining); err != nil || remaining != "boundary" {
		t.Fatalf("retention left %q, err %v", remaining, err)
	}
	if _, err := m.DB.ExecContext(ctx, `CREATE TRIGGER settings_audit_failure BEFORE INSERT ON audit_logs BEGIN SELECT RAISE(ABORT, 'test'); END`); err != nil {
		t.Fatal(err)
	}
	requireStatus(t, settingsRequest(ctx, h, http.MethodPatch, `{"audit_retention_days":5}`), http.StatusInternalServerError)
	if s, err := m.Get(ctx); err != nil || s.AuditRetentionDays != 7 {
		t.Fatalf("patch not rolled back: %+v %v", s, err)
	}
}

func TestInstallURLFallsBackToStartupPublicURL(t *testing.T) {
	m, h := settingFixture(t)
	m.PublicURL = &url.URL{Scheme: "https", Host: "startup.example"}
	ctx := t.Context()
	if s, err := m.Get(ctx); err != nil || s.PublicURL != "https://startup.example" {
		t.Fatalf("startup fallback absent: %+v %v", s, err)
	}
	w := settingsRequest(ctx, h, http.MethodGet, "")
	requireStatus(t, w, http.StatusOK)
	if !strings.Contains(w.Body.String(), `"public_url":""`) {
		t.Fatal("runtime configuration unexpectedly stored")
	}
	requireStatus(t, settingsRequest(ctx, h, http.MethodPatch, `{"public_url":"https://override.example"}`), http.StatusOK)
	if s, err := m.Get(ctx); err != nil || s.PublicURL != "https://override.example" {
		t.Fatalf("override absent: %+v %v", s, err)
	}
	requireStatus(t, settingsRequest(ctx, h, http.MethodPatch, `{"public_url":""}`), http.StatusOK)
	if s, err := m.Get(ctx); err != nil || s.PublicURL != "https://startup.example" {
		t.Fatalf("fallback not restored: %+v %v", s, err)
	}
}

func TestInvalidStoredSettingFallsBackAndCanBeRepaired(t *testing.T) {
	m, h := settingFixture(t)
	if _, err := m.DB.ExecContext(t.Context(), `INSERT INTO settings(key,value,updated_at) VALUES ('general.audit_retention_days','null',0),('general.timezone','"Never/AZone"',0)`); err != nil {
		t.Fatal(err)
	}
	if s, err := m.Get(t.Context()); err != nil || s.AuditRetentionDays != defaults().AuditRetentionDays || s.Timezone != "UTC" {
		t.Fatalf("default fallback: %+v %v", s, err)
	}
	requireStatus(t, settingsRequest(t.Context(), h, http.MethodPatch, `{"timezone":"Asia/Shanghai","audit_retention_days":14}`), 200)
	if s, err := m.Get(t.Context()); err != nil || s.AuditRetentionDays != 14 || s.Timezone != "Asia/Shanghai" {
		t.Fatalf("repair not persisted: %+v %v", s, err)
	}
}
