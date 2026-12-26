package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

func remote(ip string) func(*http.Request) {
	return func(r *http.Request) { r.RemoteAddr = net.JoinHostPort(ip, "8080") }
}

func readReply[T any](t *testing.T, data []byte) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRateLimitPrecedesKDFAndCannotBeBypassedWithForwardingHeader(t *testing.T) {
	f := fixture(t)
	w := f.request("POST", "/auth/setup", setupRequest, nil, nil)
	expectStatus(t, w, http.StatusCreated)
	feed := f.Bus.Subscribe(10)
	defer feed.Close()
	bad := strings.Replace(loginRequest, "fictional long password", "wrong test password", 1)
	for i := range maxFailures {
		w = f.request("POST", "/auth/login", bad, nil, func(r *http.Request) { r.Header.Set("X-Forwarded-For", fmt.Sprintf("198.51.100.%d", i+10)) })
		expectStatus(t, w, http.StatusUnauthorized)
	}
	// Enforce that a rate-limited request does not even try to take a KDF queue slot.
	for range cap(f.passwordAdmission) {
		f.passwordAdmission <- struct{}{}
	}
	for i := range 2 {
		w = f.request("POST", "/auth/login", loginRequest, nil, func(r *http.Request) { r.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", i+11)) })
		expectStatus(t, w, http.StatusTooManyRequests)
		if w.Header().Get("Retry-After") == "" {
			t.Fatal("missing Retry-After")
		}
	}
	for range cap(f.passwordAdmission) {
		<-f.passwordAdmission
	}
	w = f.request("POST", "/auth/login", bad, nil, remote("192.0.2.12"))
	expectStatus(t, w, http.StatusUnauthorized)
	w = f.request("POST", "/auth/login", loginRequest, nil, remote("192.0.2.12"))
	expectStatus(t, w, http.StatusOK)
	for range maxFailures + 1 {
		select {
		case e := <-feed.C:
			if e.Topic != events.LoginFailed || e.Data != nil {
				t.Fatal("unexpected event data")
			}
		default:
			t.Fatal("missing login failure event independent of audit quota")
		}
	}
	select {
	case <-feed.C:
		t.Fatal("rate-limited request emitted a login failure event")
	default:
	}
	var count int
	for _, q := range []struct {
		sql   string
		count int
	}{
		{`SELECT COUNT(*) FROM audit_logs WHERE action='auth.login' AND result='failure' AND ip='192.0.2.10'`, perSourceFailureAuditLimit},
		{`SELECT COUNT(*) FROM audit_logs WHERE action='auth.login' AND result='failure' AND ip='192.0.2.12'`, 1},
		{`SELECT COUNT(*) FROM audit_logs WHERE action='auth.login' AND result='success'`, 1},
	} {
		if err := f.DB.QueryRowContext(t.Context(), q.sql).Scan(&count); err != nil || count != q.count {
			t.Fatalf("count %d, expected %d: %v", count, q.count, err)
		}
	}
	if err := f.flushThrottle(t.Context()); err != nil {
		t.Fatal(err)
	}
	var line string
	if err := f.DB.QueryRowContext(t.Context(), `SELECT detail FROM audit_logs WHERE action='auth.failure_summary'`).Scan(&line); err != nil {
		t.Fatal(err)
	}
	counts := readReply[map[string]any](t, []byte(line))
	if counts["omitted_failures"] != float64(maxFailures-perSourceFailureAuditLimit) || counts["rate_limited_attempts"] != float64(2) || counts["source_count"] != float64(1) {
		t.Fatal(line)
	}
	if _, err := f.DB.ExecContext(t.Context(), `UPDATE login_attempts SET created_at = ? WHERE ip='192.0.2.10'`, store.Millis(time.Now().Add(-failureWindow-time.Second))); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, f.request("POST", "/auth/login", loginRequest, nil, nil), http.StatusOK)
}

func TestFailedAuditsIgnoreFutureTimestamps(t *testing.T) {
	f := fixture(t)
	if _, err := f.DB.ExecContext(t.Context(), `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i < 130)
		INSERT INTO audit_logs (id, actor, action, ip, result, created_at) SELECT 'future_'||i, 'admin', 'auth.login', '192.0.2.10', 'failure', ? FROM n`, store.Millis(time.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	w := f.request("POST", "/auth/login", loginRequest, nil, nil)
	expectStatus(t, w, http.StatusUnauthorized)
	var count int
	if err := f.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM audit_logs WHERE id LIKE 'aud_%' AND action='auth.login' AND result='failure'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("current failure not recorded: %d %v", count, err)
	}
}

func TestAuthWritesRejectConfiguredOriginMismatchAndLastSeenIsBestEffort(t *testing.T) {
	f := fixture(t)
	f.PublicURL = &url.URL{Scheme: "https", Host: "panel.example"}
	var err error
	f.handler, err = httpapi.New(httpapi.Options{Log: f.Log, AdminAuth: f, AgentAuth: f, Ready: f.DB.PingContext,
		PublicURL: f.PublicURL, Modules: []httpapi.Module{f}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, body string }{{"/auth/setup", setupRequest}, {"/auth/login", loginRequest}} {
		w := f.request("POST", tc.path, tc.body, nil, func(r *http.Request) {
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			r.Header.Set("Origin", "https://external.example:8443")
		})
		expectStatus(t, w, http.StatusForbidden)
		if !strings.Contains(w.Body.String(), "cross_origin_denied") {
			t.Fatal(w.Body.String())
		}
	}
	w := f.request("POST", "/auth/setup", setupRequest, nil, nil)
	expectStatus(t, w, http.StatusCreated)
	cookie := findCookie(t, w)
	if _, err := f.DB.ExecContext(t.Context(), `UPDATE sessions SET last_seen_at=0;
		CREATE TRIGGER fail_touch BEFORE UPDATE OF last_seen_at ON sessions BEGIN SELECT RAISE(ABORT, 'test'); END`); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, f.request("GET", "/auth/me", "", cookie, nil), http.StatusOK)
	var n int64
	if err := f.DB.QueryRowContext(t.Context(), `SELECT last_seen_at FROM sessions`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("last_seen update unexpectedly succeeded: %d %v", n, err)
	}
}

func TestPasswordChangeRevokesOthersAndRequiresOldPassword(t *testing.T) {
	f := fixture(t)
	w := f.request("POST", "/auth/setup", setupRequest, nil, nil)
	expectStatus(t, w, http.StatusCreated)
	current := findCookie(t, w)
	w = f.request("POST", "/auth/login", loginRequest, nil, nil)
	expectStatus(t, w, http.StatusOK)
	other := findCookie(t, w)
	makeBody := func(old string) string {
		return fmt.Sprintf(`{"current_password":%q,"new_password":"new fictional long password"}`, old)
	}
	w = f.request("POST", "/auth/password", makeBody("wrong password"), current, nil)
	requireField(t, w, "current_password", "invalid_credentials")
	expectStatus(t, f.request("GET", "/auth/me", "", current, nil), http.StatusOK)
	expectStatus(t, f.request("GET", "/auth/me", "", other, nil), http.StatusOK)
	expectStatus(t, f.request("POST", "/auth/password", makeBody("fictional long password"), current, nil), http.StatusNoContent)
	expectStatus(t, f.request("GET", "/auth/me", "", other, nil), http.StatusUnauthorized)
	expectStatus(t, f.request("GET", "/auth/me", "", current, nil), http.StatusOK)
	expectStatus(t, f.request("POST", "/auth/login", loginRequest, nil, nil), http.StatusUnauthorized)
	w = f.request("POST", "/auth/login", strings.Replace(loginRequest, "fictional long password", "new fictional long password", 1), nil, nil)
	expectStatus(t, w, http.StatusOK)
}

func TestTOTPAndRecoverySingleUseWithEncryptedStorage(t *testing.T) {
	const pass = "fictional long password"
	f := fixture(t)
	now := time.Unix(1_700_000_000, 0)
	f.totpClock = func() time.Time { return now }
	if got := totpAt([]byte("12345678901234567890"), 1); got != "287082" {
		t.Fatalf("RFC 6238 SHA1 six-digit vector: %s", got)
	}
	w := f.request("POST", "/auth/setup", setupRequest, nil, nil)
	expectStatus(t, w, http.StatusCreated)
	cookie := findCookie(t, w)
	w = f.request("POST", "/auth/login", loginRequest, nil, nil)
	expectStatus(t, w, http.StatusOK)
	other := findCookie(t, w)
	sessionID := func(cookie *http.Cookie) string {
		t.Helper()
		hash := sha256.Sum256([]byte(cookie.Value))
		var id string
		if err := f.DB.QueryRowContext(t.Context(), `SELECT id FROM sessions WHERE token_hash=?`, hash[:]).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	ownerID, otherID := sessionID(cookie), sessionID(other)
	var notified []string
	f.SessionsRevoked = func(ids []string) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		for _, id := range ids {
			if valid, err := f.SessionValid(ctx, id); err != nil || valid || id == ownerID {
				t.Errorf("unexpected revoked session valid=%v error=%v", valid, err)
			}
		}
		notified = append(notified, ids...)
	}
	w = f.request("POST", "/auth/totp/setup", `{"password":"wrong password"}`, cookie, nil)
	requireField(t, w, "password", "invalid_credentials")
	w = f.request("POST", "/auth/totp/setup", fmt.Sprintf(`{"password":%q}`, pass), cookie, nil)
	expectStatus(t, w, http.StatusOK)
	issued := readReply[map[string]string](t, w.Body.Bytes())
	u, err := url.Parse(issued["otpauth_url"])
	if err != nil || u.Scheme != "otpauth" || u.Query().Get("secret") != issued["secret"] {
		t.Fatal("invalid provisioning URI")
	}
	raw, err := totpEncoding.DecodeString(issued["secret"])
	if err != nil || len(raw) != 20 {
		t.Fatal("unexpected secret encoding")
	}
	checkEncrypted := func(column, aad string) {
		t.Helper()
		var enc []byte
		if err := f.DB.QueryRowContext(t.Context(), `SELECT `+column+` FROM admin WHERE id=1`).Scan(&enc); err != nil {
			t.Fatal(err)
		}
		decrypted, err := f.Secrets.Open(aad, enc)
		if err != nil || !bytes.Equal(decrypted, raw) || bytes.Contains(enc, raw) || bytes.Contains(enc, []byte(issued["secret"])) {
			t.Fatal("TOTP secret not stored as authenticated ciphertext")
		}
	}
	checkEncrypted("totp_pending_enc", pendingAAD)
	step := now.Unix() / totpStep
	code := totpAt(raw, step)
	w = f.request("POST", "/auth/totp/enable", fmt.Sprintf(`{"code":%q}`, code), other, nil)
	expectStatus(t, w, http.StatusConflict)
	if len(notified) != 0 {
		t.Fatal("failed enable notified revocation")
	}
	w = f.request("POST", "/auth/totp/enable", fmt.Sprintf(`{"code":%q}`, code), cookie, nil)
	expectStatus(t, w, http.StatusOK)
	if len(notified) != 1 || notified[0] != otherID {
		t.Fatalf("enable notified %v, want only the other session", notified)
	}
	notified = nil
	checkEncrypted("totp_secret_enc", totpAAD)
	codes := readReply[struct{ Codes []string }](t, w.Body.Bytes()).Codes
	if len(codes) != recoveryCount {
		t.Fatalf("expected %d recovery codes", recoveryCount)
	}
	var stored []byte
	digest := sha256.Sum256([]byte(codes[0]))
	if err := f.DB.QueryRowContext(t.Context(), `SELECT code_hash FROM admin_recovery_codes WHERE code_hash=?`, digest[:]).Scan(&stored); err != nil || !bytes.Equal(stored, digest[:]) {
		t.Fatal("recovery code not hashed")
	}
	w = f.request("POST", "/auth/login", loginRequest, nil, nil)
	expectStatus(t, w, http.StatusUnauthorized)
	if !strings.Contains(w.Body.String(), "totp_required") || len(w.Result().Cookies()) != 0 {
		t.Fatal("password alone bypassed MFA")
	}
	withCode := func(s string) string {
		return strings.TrimSuffix(loginRequest, "}") + fmt.Sprintf(`,"totp_code":%q}`, s)
	}
	w = f.request("POST", "/auth/login", withCode(code), nil, nil)
	expectStatus(t, w, http.StatusUnauthorized)
	if !strings.Contains(w.Body.String(), "invalid_totp") {
		t.Fatal(w.Body.String())
	}
	now = now.Add(30 * time.Second)
	code = totpAt(raw, step+1)
	expectStatus(t, f.request("POST", "/auth/login", withCode(code), nil, nil), http.StatusOK)
	expectStatus(t, f.request("POST", "/auth/login", withCode(code), nil, nil), http.StatusUnauthorized)
	var wg sync.WaitGroup
	results := make(chan int, 2)
	for _, ip := range []string{"192.0.2.20", "192.0.2.21"} {
		wg.Go(func() { results <- f.request("POST", "/auth/login", withCode(codes[0]), nil, remote(ip)).Code })
	}
	wg.Wait()
	close(results)
	counts := map[int]int{}
	for result := range results {
		counts[result]++
	}
	if counts[200] != 1 || counts[401] != 1 {
		t.Fatal(counts)
	}
	var beforeDisable int
	if err := f.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM sessions WHERE id <> ?`, ownerID).Scan(&beforeDisable); err != nil || beforeDisable == 0 {
		t.Fatalf("disable fixture has no other sessions: %d %v", beforeDisable, err)
	}
	w = f.request("POST", "/auth/totp/disable", fmt.Sprintf(`{"password":%q,"code":%q}`, pass, codes[1]), cookie, remote("192.0.2.22"))
	expectStatus(t, w, http.StatusNoContent)
	if len(notified) != beforeDisable {
		t.Fatalf("disable notified %d sessions, want %d", len(notified), beforeDisable)
	}
	expectStatus(t, f.request("POST", "/auth/login", loginRequest, nil, remote("192.0.2.22")), http.StatusOK)
	w = f.request("GET", "/audit-logs", "", cookie, nil)
	expectStatus(t, w, http.StatusOK)
	for _, forbidden := range []string{issued["secret"], codes[0], codes[1], pass} {
		if strings.Contains(w.Body.String(), forbidden) {
			t.Fatal("audit exposed credential")
		}
	}
}

func TestAuditQueryFiltersAndStablePages(t *testing.T) {
	f := fixture(t)
	w := f.request("POST", "/auth/setup", setupRequest, nil, nil)
	expectStatus(t, w, http.StatusCreated)
	cookie := findCookie(t, w)
	if _, err := f.DB.ExecContext(t.Context(), `INSERT INTO audit_logs (id,actor,action,target_id,result,detail,created_at) VALUES
		('a','admin','fixture.write','node-one','failure','{"url":"fake credential"}',1001),
		('b','admin','fixture.write','node-one','failure','{}',1001),
		('c','admin','fixture.write','node-one','success','{}',1001),
		('d','admin','fixture.write','node-two','failure','{}',1001),
		('e','admin','fixture.write','node-one','failure','{}',1002)`); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"b", "a"} {
		path := fmt.Sprintf("/audit-logs?action=fixture.write&target_id=node-one&result=failure&page_size=1&page=%d&from=1970-01-01T00:00:01.001Z&to=1970-01-01T00:00:01.002Z", i+1)
		w = f.request("GET", path, "", cookie, nil)
		expectStatus(t, w, http.StatusOK)
		page := readReply[httpapi.Page[auditView]](t, w.Body.Bytes())
		if page.Total != 2 || page.Page != i+1 || page.PageSize != 1 || len(page.Items) != 1 || page.Items[0].ID != want || strings.Contains(w.Body.String(), "fake credential") {
			t.Fatal(w.Body.String())
		}
	}
	w = f.request("GET", "/audit-logs?action=%27%20OR%201%3D1", "", cookie, nil)
	expectStatus(t, w, http.StatusOK)
	if !strings.Contains(w.Body.String(), `"items":[]`) {
		t.Fatal(w.Body.String())
	}
}

func TestSessionValidDoesNotTouchAndRejectsRevokedOrExpired(t *testing.T) {
	f := fixture(t)
	w := f.request("POST", "/auth/setup", setupRequest, nil, nil)
	expectStatus(t, w, http.StatusCreated)
	cookie := findCookie(t, w)
	var sid string
	if err := f.DB.QueryRowContext(t.Context(), `SELECT id FROM sessions`).Scan(&sid); err != nil {
		t.Fatal(err)
	}
	if _, err := f.DB.ExecContext(t.Context(), `UPDATE sessions SET last_seen_at = 0`); err != nil {
		t.Fatal(err)
	}
	if active, err := f.SessionValid(t.Context(), sid); !active || err != nil {
		t.Fatalf("valid session: %v %v", active, err)
	}
	var seen int64
	if err := f.DB.QueryRowContext(t.Context(), `SELECT last_seen_at FROM sessions`).Scan(&seen); err != nil || seen != 0 {
		t.Fatalf("query mutated session: %d %v", seen, err)
	}
	expectStatus(t, f.request("POST", "/auth/logout", "", cookie, nil), http.StatusNoContent)
	if active, err := f.SessionValid(t.Context(), sid); active || err != nil {
		t.Fatalf("revoked session: %v %v", active, err)
	}
	expectStatus(t, f.request("POST", "/auth/login", loginRequest, nil, nil), http.StatusOK)
	if err := f.DB.QueryRowContext(t.Context(), `SELECT id FROM sessions`).Scan(&sid); err != nil {
		t.Fatal(err)
	}
	if _, err := f.DB.ExecContext(t.Context(), `UPDATE sessions SET expires_at = 1`); err != nil {
		t.Fatal(err)
	}
	if active, err := f.SessionValid(t.Context(), sid); active || err != nil {
		t.Fatalf("expired session: %v %v", active, err)
	}
}
