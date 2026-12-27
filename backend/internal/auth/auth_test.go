package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const setupRequest = `{"setup_token":"fixture-initialization","username":"owner","password":"fictional long password"}`
const loginRequest = `{"username":"owner","password":"fictional long password"}`

type authFixture struct {
	*Module
	handler http.Handler
}

func (f authFixture) AuthenticateAgent(*http.Request) (httpapi.Principal, error) {
	return httpapi.Principal{}, apierr.Unauthorized()
}

func fixture(t *testing.T) *authFixture {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "zfrp.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	box, err := secret.NewBox(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	f := &authFixture{Module: New(Deps{DB: db, Log: log, Secrets: box, Bus: events.NewBus(), SetupToken: "fixture-initialization"})}
	f.handler, err = httpapi.New(httpapi.Options{Log: log, AdminAuth: f, AgentAuth: f, Ready: db.PingContext, Modules: []httpapi.Module{f}})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *authFixture) request(method, path, body string, cookie *http.Cookie, edit func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://panel.example"+httpapi.Prefix+path, strings.NewReader(body))
	r.RemoteAddr = "192.0.2.10:12345"
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		r.AddCookie(cookie)
	}
	if edit != nil {
		edit(r)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

func expectStatus(t *testing.T, w *httptest.ResponseRecorder, status int) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status %d, want %d: %s", w.Code, status, w.Body.String())
	}
}

func findCookie(t *testing.T, w *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range w.Result().Cookies() {
		if c.Name == cookieName {
			return c
		}
	}
	t.Fatal("no session cookie")
	return nil
}

func TestSetupRequiresCodeAndHasSingleWinner(t *testing.T) {
	f := fixture(t)
	w := f.request("GET", "/auth/setup", "", nil, nil)
	expectStatus(t, w, http.StatusOK)
	if !strings.Contains(w.Body.String(), `"initialized":false`) {
		t.Fatal(w.Body.String())
	}
	for _, token := range []string{"", "wrong"} {
		w = f.request("POST", "/auth/setup", strings.Replace(setupRequest, "fixture-initialization", token, 1), nil, nil)
		expectStatus(t, w, http.StatusForbidden)
		if len(w.Result().Cookies()) != 0 {
			t.Fatal("invalid setup issued a session")
		}
	}
	var wg sync.WaitGroup
	results := make(chan int, 2)
	for range 2 {
		wg.Go(func() { results <- f.request("POST", "/auth/setup", setupRequest, nil, nil).Code })
	}
	wg.Wait()
	close(results)
	counts := map[int]int{}
	for status := range results {
		counts[status]++
	}
	if counts[http.StatusCreated] != 1 || counts[http.StatusConflict] != 1 {
		t.Fatal(counts)
	}
	for _, table := range []string{"admin", "sessions", "audit_logs WHERE action='auth.setup' AND result='success'"} {
		var n int
		if err := f.DB.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s: count %d, err %v", table, n, err)
		}
	}
}

func TestLoginRotatesSessionAndStoresOnlyHashes(t *testing.T) {
	f := fixture(t)
	fixation := &http.Cookie{Name: cookieName, Value: randomToken(32)}
	w := f.request("POST", "/auth/setup", setupRequest, fixation, func(r *http.Request) { r.TLS = &tls.ConnectionState{} })
	expectStatus(t, w, http.StatusCreated)
	first := findCookie(t, w)
	if first.Value == fixation.Value || !first.Secure || !first.HttpOnly || first.SameSite != http.SameSiteStrictMode || first.Domain != "" {
		t.Fatal("invalid session cookie policy")
	}
	expectStatus(t, f.request("GET", "/auth/me", "", fixation, nil), http.StatusUnauthorized)
	expectStatus(t, f.request("GET", "/auth/me", "", first, nil), http.StatusOK)
	w = f.request("POST", "/auth/login", loginRequest, first, func(r *http.Request) {
		r.TLS = &tls.ConnectionState{}
		r.Header.Set("Origin", "https://panel.example")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
	})
	expectStatus(t, w, http.StatusOK)
	second := findCookie(t, w)
	if !second.Secure || second.Value == first.Value {
		t.Fatal("session not rotated with Secure cookie over TLS")
	}
	expectStatus(t, f.request("GET", "/auth/me", "", first, nil), http.StatusUnauthorized)
	var stored []byte
	var sid, password string
	err := f.DB.QueryRowContext(t.Context(), `SELECT sessions.id, token_hash, password_hash FROM sessions CROSS JOIN admin`).Scan(&sid, &stored, &password)
	want := sha256.Sum256([]byte(second.Value))
	if err != nil || string(stored) != string(want[:]) || sid == second.Value || !strings.HasPrefix(password, passwordPrefix) || strings.Contains(password, "fictional long password") {
		t.Fatalf("unexpected stored session or password representation (%v)", err)
	}
	w = f.request("GET", "/auth/sessions", "", second, nil)
	expectStatus(t, w, http.StatusOK)
	if strings.Contains(w.Body.String(), second.Value) || !strings.Contains(w.Body.String(), `"current":true`) {
		t.Fatal("invalid session list")
	}
	expectStatus(t, f.request("POST", "/auth/logout", "", second, func(r *http.Request) {
		r.Header.Set("Origin", "https://attacker.example")
	}), http.StatusForbidden)
	w = f.request("POST", "/auth/logout", "", second, nil)
	expectStatus(t, w, http.StatusNoContent)
	if findCookie(t, w).MaxAge >= 0 {
		t.Fatal("logout did not clear cookie")
	}
	expectStatus(t, f.request("GET", "/auth/me", "", second, nil), http.StatusUnauthorized)
}

func TestUnknownUserAndWrongPasswordSameError(t *testing.T) {
	f := fixture(t)
	missing := f.request("POST", "/auth/login", loginRequest, nil, nil)
	expectStatus(t, f.request("POST", "/auth/setup", setupRequest, nil, nil), http.StatusCreated)
	unknown := f.request("POST", "/auth/login", strings.Replace(loginRequest, "owner", "not-owner", 1), nil, nil)
	bad := f.request("POST", "/auth/login", strings.Replace(loginRequest, "fictional long password", "wrong password", 1), nil, nil)
	for _, w := range []*httptest.ResponseRecorder{missing, unknown, bad} {
		expectStatus(t, w, http.StatusUnauthorized)
		if !strings.Contains(w.Body.String(), `"code":"invalid_credentials"`) || len(w.Result().Cookies()) != 0 {
			t.Fatal(w.Body.String())
		}
	}
}

func TestExpiredSessionAndCrossSiteLoginDenied(t *testing.T) {
	f := fixture(t)
	w := f.request("POST", "/auth/setup", setupRequest, nil, nil)
	expectStatus(t, w, http.StatusCreated)
	cookie := findCookie(t, w)
	for _, site := range []string{"cross-site", "same-site"} {
		w = f.request("POST", "/auth/login", loginRequest, nil, func(r *http.Request) {
			r.Header.Set("Sec-Fetch-Site", site)
		})
		expectStatus(t, w, http.StatusForbidden)
	}
	w = f.request("POST", "/auth/login", loginRequest, nil, func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") })
	expectStatus(t, w, http.StatusBadRequest)
	if _, err := f.DB.ExecContext(t.Context(), `UPDATE sessions SET expires_at = ?`, time.Now().Add(-time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, f.request("GET", "/auth/me", "", cookie, nil), http.StatusUnauthorized)
}

func TestAuditorRedactsNestedDetailsAndUsesTransaction(t *testing.T) {
	f := fixture(t)
	entry := AuditEntry{Actor: "system", Action: "test.fixture", Detail: map[string]any{
		"count": 1, "nested": []any{map[string]string{"authToken": "fake access token", "private-key": "fake private key", "recoveryCodes": "fake recovery codes"}},
		"options": struct{ Password string }{"fake database password"},
	}}
	rollback := errors.New("test rollback")
	err := f.DB.Tx(t.Context(), func(tx *sql.Tx) error {
		if err := f.Record(t.Context(), tx, entry); err != nil {
			return err
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	var count int
	if err := f.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM audit_logs`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("audit did not roll back: %d, %v", count, err)
	}
	if err := f.Record(context.Background(), nil, entry); err != nil {
		t.Fatal(err)
	}
	var detail string
	if err := f.DB.QueryRowContext(t.Context(), `SELECT detail FROM audit_logs`).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(detail, "fake ") || strings.Count(detail, "[已脱敏]") != 4 || !strings.Contains(detail, `"count":1`) {
		t.Fatal(detail)
	}
}

func TestConfiguredPublicOriginAndSecureCookie(t *testing.T) {
	f := fixture(t)
	w := f.request("POST", "/auth/setup", setupRequest, nil, func(r *http.Request) { r.Header.Set("X-Forwarded-Proto", "https") })
	expectStatus(t, w, http.StatusCreated)
	if findCookie(t, w).Secure {
		t.Fatal("untrusted forwarding header influenced cookie")
	}
	public, err := url.Parse("https://external.example:8443")
	if err != nil {
		t.Fatal(err)
	}
	f.PublicURL = public
	f.handler, err = httpapi.New(httpapi.Options{Log: f.Log, AdminAuth: f, AgentAuth: f, Ready: f.DB.PingContext,
		PublicURL: public, Modules: []httpapi.Module{f}})
	if err != nil {
		t.Fatal(err)
	}
	for _, oldOrigin := range []string{"https://panel.example", "https://external.example", "http://external.example:8443"} {
		w = f.request("POST", "/auth/login", loginRequest, nil, func(r *http.Request) {
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			r.Header.Set("Origin", oldOrigin)
		})
		expectStatus(t, w, http.StatusForbidden)
	}
	for _, origin := range []string{public.String(), ""} {
		w = f.request("POST", "/auth/login", loginRequest, nil, func(r *http.Request) {
			r.Host = "upstream.example"
			if origin != "" {
				r.Header.Set("Origin", origin)
			}
		})
		expectStatus(t, w, http.StatusOK)
		if !findCookie(t, w).Secure {
			t.Fatal("configured HTTPS address did not force Secure")
		}
	}
}

func TestAuditRedactsContractWriteOnlyFields(t *testing.T) {
	for _, field := range []string{"auth_token", "secret_key", "http_password", "lb_group_key", "plugin_password", "bot_token", "password", "url", "signing_secret", "passphrase", "request_headers", "response_headers", "X-Auth-Key", "private-key", "recoveryCodes"} {
		t.Run(field, func(t *testing.T) {
			data := map[string]any{field: "sample credential"}
			redactDetail(data)
			if data[field] != "[已脱敏]" {
				t.Fatal("sensitive field wasn't redacted")
			}
		})
	}
}

func TestAuditFailureRollsBackSetupAndLogin(t *testing.T) {
	f := fixture(t)
	denyAudit := func() {
		t.Helper()
		if _, err := f.DB.ExecContext(t.Context(), `CREATE TRIGGER reject_audit BEFORE INSERT ON audit_logs
			BEGIN SELECT RAISE(ABORT, 'test audit failure'); END`); err != nil {
			t.Fatal(err)
		}
	}
	denyAudit()
	w := f.request("POST", "/auth/setup", setupRequest, nil, nil)
	expectStatus(t, w, http.StatusInternalServerError)
	if len(w.Result().Cookies()) != 0 {
		t.Fatal("failed setup issued cookie")
	}
	found, err := f.Initialized(t.Context())
	if err != nil || found {
		t.Fatalf("failed setup left admin: %v %v", found, err)
	}
	if _, err := f.DB.ExecContext(t.Context(), `DROP TRIGGER reject_audit`); err != nil {
		t.Fatal(err)
	}
	w = f.request("POST", "/auth/setup", setupRequest, nil, nil)
	expectStatus(t, w, http.StatusCreated)
	cookie := findCookie(t, w)
	denyAudit()
	w = f.request("POST", "/auth/login", loginRequest, cookie, nil)
	expectStatus(t, w, http.StatusInternalServerError)
	if len(w.Result().Cookies()) != 0 {
		t.Fatal("failed login issued cookie")
	}
	expectStatus(t, f.request("GET", "/auth/me", "", cookie, nil), http.StatusOK)
}

func TestSetupCodeOutputAndStrength(t *testing.T) {
	f := fixture(t)
	m := New(Deps{DB: f.DB, Log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, &slog.HandlerOptions{Level: slog.LevelError}))})
	var out bytes.Buffer
	if err := m.announceSetup(t.Context(), &out); err != nil || !strings.Contains(out.String(), m.setupCode) {
		t.Fatalf("generated setup code not printed at error log level: %v", err)
	}
	out.Reset()
	if err := f.announceSetup(t.Context(), &out); err != nil || out.Len() != 0 {
		t.Fatal("configured code printed")
	}
	f.setupCode = "short"
	if err := f.announceSetup(t.Context(), &out); err == nil || strings.Contains(err.Error(), f.setupCode) {
		t.Fatal("weak code not rejected safely")
	}
	w := f.request("POST", "/auth/setup", strings.Replace(setupRequest, "fixture-initialization", "short", 1), nil, nil)
	expectStatus(t, w, http.StatusForbidden)
}

func TestPasswordQueueLimitAndTimeout(t *testing.T) {
	m := New(Deps{})
	for range cap(m.passwordSlots) {
		if err := m.acquirePassword(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	for range cap(m.passwordAdmission) - cap(m.passwordSlots) {
		m.passwordAdmission <- struct{}{}
	}
	if got := apierr.From(m.acquirePassword(t.Context())).Code; got != "auth_busy" {
		t.Fatalf("admission limit: %s", got)
	}
	<-m.passwordAdmission
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if got := apierr.From(m.acquirePassword(ctx)).Code; got != "auth_busy" {
		t.Fatalf("queue wait timeout: %s", got)
	}
	if len(m.passwordAdmission) != cap(m.passwordAdmission)-1 {
		t.Fatal("admission slot leaked")
	}
}

func TestRevokeOnlySelectedSessions(t *testing.T) {
	f := fixture(t)
	w := f.request("POST", "/auth/setup", setupRequest, nil, nil)
	expectStatus(t, w, http.StatusCreated)
	current := findCookie(t, w)
	w = f.request("POST", "/auth/login", loginRequest, nil, nil)
	expectStatus(t, w, http.StatusOK)
	other := findCookie(t, w)
	w = f.request("POST", "/auth/login", loginRequest, nil, nil)
	expectStatus(t, w, http.StatusOK)
	third := findCookie(t, w)
	sidHash := sha256.Sum256([]byte(other.Value))
	var sid string
	if err := f.DB.QueryRowContext(t.Context(), `SELECT id FROM sessions WHERE token_hash = ?`, sidHash[:]).Scan(&sid); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, f.request("DELETE", "/auth/sessions/"+sid, "", current, nil), http.StatusNoContent)
	expectStatus(t, f.request("GET", "/auth/me", "", other, nil), http.StatusUnauthorized)
	expectStatus(t, f.request("GET", "/auth/me", "", third, nil), http.StatusOK)
	expectStatus(t, f.request("DELETE", "/auth/sessions", "", current, nil), http.StatusNoContent)
	expectStatus(t, f.request("GET", "/auth/me", "", third, nil), http.StatusUnauthorized)
	expectStatus(t, f.request("GET", "/auth/me", "", current, nil), http.StatusOK)
}

func TestPasswordLengthBoundaries(t *testing.T) {
	for _, tc := range []struct {
		length int
		valid  bool
	}{{7, false}, {8, true}, {128, true}, {129, false}} {
		if got := validPassword("password", strings.Repeat("界", tc.length)) == nil; got != tc.valid {
			t.Fatalf("length %d: %v", tc.length, got)
		}
	}
}

func TestSetupAndChangePasswordMinimumLength(t *testing.T) {
	for _, tc := range []struct{ name, initial, replacement string }{
		{"ascii", "a", "b"}, {"multibyte", "🧪", "界"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fixture(t)
			setup := func(n int) *httptest.ResponseRecorder {
				body := fmt.Sprintf(`{"setup_token":"fixture-initialization","username":"owner","password":%q}`, strings.Repeat(tc.initial, n))
				return f.request("POST", "/auth/setup", body, nil, nil)
			}
			requireField(t, setup(7), "password", "invalid")
			w := setup(8)
			expectStatus(t, w, http.StatusCreated)
			current := findCookie(t, w)
			change := func(n int) *httptest.ResponseRecorder {
				body := fmt.Sprintf(`{"current_password":%q,"new_password":%q}`, strings.Repeat(tc.initial, 8), strings.Repeat(tc.replacement, n))
				return f.request("POST", "/auth/password", body, current, nil)
			}
			requireField(t, change(7), "new_password", "invalid")
			expectStatus(t, change(8), http.StatusNoContent)
			login := fmt.Sprintf(`{"username":"owner","password":%q}`, strings.Repeat(tc.replacement, 8))
			expectStatus(t, f.request("POST", "/auth/login", login, nil, nil), http.StatusOK)
		})
	}
}
