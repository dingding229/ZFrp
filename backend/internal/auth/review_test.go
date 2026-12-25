package auth

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

func requireField(t *testing.T, w *httptest.ResponseRecorder, field, code string) {
	t.Helper()
	expectStatus(t, w, 422)
	body := readReply[struct {
		Error struct {
			Code   string
			Fields []struct{ Field, Code string }
		}
	}](t, w.Body.Bytes())
	if body.Error.Code != "validation_failed" || len(body.Error.Fields) != 1 || body.Error.Fields[0].Field != field || body.Error.Fields[0].Code != code {
		t.Fatal(w.Body.String())
	}
}

func TestIPv6PrefixRateAndAuditLimitWithConcurrentRequests(t *testing.T) {
	f := fixture(t)
	expectStatus(t, f.request("POST", "/auth/setup", setupRequest, nil, nil), 201)
	bad := strings.Replace(loginRequest, "fictional long password", "wrong test password", 1)
	var group sync.WaitGroup
	statuses := make(chan int, 9)
	for i := 1; i <= 9; i++ {
		group.Go(func() {
			statuses <- f.request("POST", "/auth/login", bad, nil, remote(fmt.Sprintf("2001:db8:1:5::%x", i))).Code
		})
	}
	group.Wait()
	close(statuses)
	counts := map[int]int{}
	for result := range statuses {
		counts[result]++
	}
	if counts[401] != 5 || counts[429] != 4 {
		t.Fatal(counts)
	}
	expectStatus(t, f.request("POST", "/auth/login", loginRequest, nil, remote("2001:db8:1:6::1")), 200)
	var distinct int
	if err := f.DB.QueryRowContext(t.Context(), `SELECT count(DISTINCT ip) FROM audit_logs WHERE action='auth.login' AND result='failure' AND source_key='2001:db8:1:5::/64'`).Scan(&distinct); err != nil || distinct != 3 {
		t.Fatal(distinct, err)
	}
}

func TestUncheckedAttemptsDoNotConsumeFailureQuota(t *testing.T) {
	f := fixture(t)
	expectStatus(t, f.request("POST", "/auth/setup", setupRequest, nil, nil), 201)
	for range cap(f.passwordAdmission) {
		f.passwordAdmission <- struct{}{}
	}
	for range 7 {
		expectStatus(t, f.request("POST", "/auth/login", loginRequest, nil, nil), 503)
	}
	for range cap(f.passwordAdmission) {
		<-f.passwordAdmission
	}
	expectStatus(t, f.request("POST", "/auth/login", loginRequest, nil, nil), 200)
	var failures int
	if err := f.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM login_attempts WHERE success=0`).Scan(&failures); err != nil || failures != 0 {
		t.Fatalf("unverified requests left quota records: %d, %v", failures, err)
	}
}

func loginWithFactor(code string) string {
	return strings.TrimSuffix(loginRequest, "}") + fmt.Sprintf(`,"totp_code":%q}`, code)
}

func TestGlobalFactorBackoffAndRecoveryEscape(t *testing.T) {
	f := fixture(t)
	now := time.Unix(1_700_000_010, 0)
	f.totpClock = func() time.Time { return now }
	w := f.request("POST", "/auth/setup", setupRequest, nil, nil)
	expectStatus(t, w, 201)
	cookie := findCookie(t, w)
	w = f.request("POST", "/auth/totp/setup", `{"password":"fictional long password"}`, cookie, nil)
	expectStatus(t, w, 200)
	key, err := totpEncoding.DecodeString(readReply[map[string]string](t, w.Body.Bytes())["secret"])
	if err != nil {
		t.Fatal(err)
	}
	step := now.Unix() / totpStep
	w = f.request("POST", "/auth/totp/enable", fmt.Sprintf(`{"code":%q}`, totpAt(key, step)), cookie, nil)
	expectStatus(t, w, 200)
	codes := readReply[struct{ Codes []string }](t, w.Body.Bytes()).Codes
	now = now.Add(30 * time.Second)
	step++
	// 从不同来源使用已知密码和无效数字验证码。
	var bad string
	for i := 0; i <= 3; i++ {
		candidate := fmt.Sprintf("%06d", i)
		if candidate != totpAt(key, step-1) && candidate != totpAt(key, step) && candidate != totpAt(key, step+1) {
			bad = candidate
			break
		}
	}
	for i := 0; i < factorBurst; i++ {
		expectStatus(t, f.request("POST", "/auth/login", loginWithFactor(bad), nil, remote(fmt.Sprintf("198.51.100.%d", i+1))), 401)
	}
	good := totpAt(key, step)
	w = f.request("POST", "/auth/login", loginWithFactor(good), nil, remote("198.51.100.100"))
	expectStatus(t, w, 429)
	a, err := strconv.Atoi(w.Header().Get("Retry-After"))
	if err != nil || a <= 0 || a > 30 {
		t.Fatal(a, err)
	}
	expectStatus(t, f.request("GET", "/auth/me", "", cookie, nil), 200)
	if _, err := f.DB.ExecContext(t.Context(), `UPDATE auth_totp_backoff SET retry_at=0`); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, f.request("POST", "/auth/login", loginWithFactor(bad), nil, remote("198.51.100.101")), 401)
	w = f.request("POST", "/auth/login", loginWithFactor(good), nil, remote("198.51.100.102"))
	expectStatus(t, w, 429)
	b, err := strconv.Atoi(w.Header().Get("Retry-After"))
	if err != nil || b <= a {
		t.Fatal(a, b, err)
	}
	expectStatus(t, f.request("POST", "/auth/login", loginWithFactor(codes[0]), nil, remote("198.51.100.103")), 200)
	// A recovered administrator can once again use a fresh TOTP; two requests must not both consume it.
	statuses := make(chan int, 2)
	var wg sync.WaitGroup
	for _, ip := range []string{"198.51.100.104", "198.51.100.105"} {
		wg.Go(func() { statuses <- f.request("POST", "/auth/login", loginWithFactor(good), nil, remote(ip)).Code })
	}
	wg.Wait()
	close(statuses)
	results := map[int]int{}
	for status := range statuses {
		results[status]++
	}
	if results[200] != 1 || results[401] != 1 {
		t.Fatal(results)
	}
	var recoveries int
	if err := f.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM audit_logs WHERE result='success' AND json_extract(detail,'$.factor')='recovery_code'`).Scan(&recoveries); err != nil || recoveries != 1 {
		t.Fatal(recoveries, err)
	}
}

func TestFactorSettingErrorsExpiredProvisioningAndChallengeBudget(t *testing.T) {
	f := fixture(t)
	now := time.Unix(1_700_000_010, 0)
	f.totpClock = func() time.Time { return now }
	w := f.request("POST", "/auth/setup", setupRequest, nil, nil)
	expectStatus(t, w, 201)
	cookie := findCookie(t, w)
	w = f.request("POST", "/auth/login", loginRequest, nil, nil)
	expectStatus(t, w, 200)
	other := findCookie(t, w)
	setup := func() []byte {
		t.Helper()
		w := f.request("POST", "/auth/totp/setup", `{"password":"fictional long password"}`, cookie, nil)
		expectStatus(t, w, 200)
		k, err := totpEncoding.DecodeString(readReply[map[string]string](t, w.Body.Bytes())["secret"])
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	key := setup()
	if _, err := f.DB.ExecContext(t.Context(), `UPDATE admin SET totp_pending_until=1`); err != nil {
		t.Fatal(err)
	}
	enable := func(c string) *httptest.ResponseRecorder {
		return f.request("POST", "/auth/totp/enable", fmt.Sprintf(`{"code":%q}`, c), cookie, nil)
	}
	expectStatus(t, enable(totpAt(key, now.Unix()/totpStep)), 409)
	if err := f.purge(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	var present bool
	if err := f.DB.QueryRowContext(t.Context(), `SELECT totp_pending_enc IS NOT NULL FROM admin`).Scan(&present); err != nil || present {
		t.Fatal(present, err)
	}
	key = setup()
	requireField(t, enable("bad"), "code", "invalid_totp")
	w = enable(totpAt(key, now.Unix()/totpStep))
	expectStatus(t, w, 200)
	codes := readReply[struct{ Codes []string }](t, w.Body.Bytes()).Codes
	expectStatus(t, f.request("GET", "/auth/me", "", other, nil), 401)
	for range maxFailures {
		w = f.request("POST", "/auth/login", loginRequest, nil, nil)
		expectStatus(t, w, 401)
		if !strings.Contains(w.Body.String(), "totp_required") {
			t.Fatal(w.Body.String())
		}
	}
	expectStatus(t, f.request("POST", "/auth/login", loginRequest, nil, nil), 429)
	w = f.request("POST", "/auth/login", loginWithFactor(codes[0]), nil, nil)
	expectStatus(t, w, 200)
	other = findCookie(t, w)
	disable := func(p, c string) *httptest.ResponseRecorder {
		return f.request("POST", "/auth/totp/disable", fmt.Sprintf(`{"password":%q,"code":%q}`, p, c), cookie, nil)
	}
	requireField(t, disable("incorrect", codes[1]), "password", "invalid_credentials")
	requireField(t, disable("fictional long password", "bad"), "code", "invalid_totp")
	expectStatus(t, f.request("GET", "/auth/me", "", cookie, nil), 200)
	expectStatus(t, disable("fictional long password", codes[1]), 204)
	expectStatus(t, f.request("GET", "/auth/me", "", other, nil), 401)
}

func TestAuditGlobalLimitAndFailedSummaryFlush(t *testing.T) {
	f := fixture(t)
	expectStatus(t, f.request("POST", "/auth/setup", setupRequest, nil, nil), 201)
	if _, err := f.DB.ExecContext(t.Context(), `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i < ?)
  INSERT INTO audit_logs(id,actor,action,result,created_at,source_key) SELECT 'seed_'||i,'admin','auth.login','failure',?,'src_'||i FROM n`, globalFailureAuditLimit, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	bad := strings.Replace(loginRequest, "fictional long password", "wrong test password", 1)
	expectStatus(t, f.request("POST", "/auth/login", bad, nil, nil), 401)
	if _, err := f.DB.ExecContext(t.Context(), `CREATE TRIGGER reject_summary BEFORE INSERT ON audit_logs WHEN NEW.action='auth.failure_summary' BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
		t.Fatal(err)
	}
	if err := f.flushThrottle(t.Context()); err == nil {
		t.Fatal("failed summary unexpectedly persisted")
	}
	if _, err := f.DB.ExecContext(t.Context(), `DROP TRIGGER reject_summary`); err != nil {
		t.Fatal(err)
	}
	if err := f.flushThrottle(t.Context()); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.DB.QueryRowContext(t.Context(), `SELECT json_extract(detail,'$.omitted_failures') FROM audit_logs WHERE action='auth.failure_summary'`).Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	expectStatus(t, f.request("POST", "/auth/login", loginRequest, nil, nil), 200)
}

func TestAuditReadSnapshotDoesNotNeedWriterLock(t *testing.T) {
	f := fixture(t)
	w := f.request("POST", "/auth/setup", setupRequest, nil, nil)
	expectStatus(t, w, 201)
	tx, err := f.DB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE admin SET updated_at=updated_at+1`); err != nil {
		t.Fatal(err)
	}
	cookie := findCookie(t, w)
	expectStatus(t, f.request("GET", "/audit-logs", "", cookie, func(r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		t.Cleanup(cancel)
		*r = *r.WithContext(ctx)
	}), 200)
}

func TestConfirmationAPIUsesSessionQuotaAndFieldError(t *testing.T) {
	f := fixture(t)
	w := f.request("POST", "/auth/setup", setupRequest, nil, nil)
	expectStatus(t, w, 201)
	cookie := findCookie(t, w)
	mux := testConfirmRoutes{f}
	var err error
	f.handler, err = httpapi.New(httpapi.Options{Log: f.Log, Ready: f.DB.PingContext, AdminAuth: f, AgentAuth: f, Modules: []httpapi.Module{mux}})
	if err != nil {
		t.Fatal(err)
	}
	for range maxFailures {
		requireField(t, f.request("POST", "/test-confirm", `{"password":"incorrect"}`, cookie, nil), "password", "invalid_credentials")
	}
	expectStatus(t, f.request("POST", "/test-confirm", `{"password":"fictional long password"}`, cookie, nil), 429)
	expectStatus(t, f.request("GET", "/unused", "", nil, nil), 404)
	var n int
	if err := f.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM audit_logs WHERE action='auth.confirm.test_operation' AND result='failure'`).Scan(&n); err != nil || n != perSourceFailureAuditLimit {
		t.Fatal(n, err)
	}
}

type testConfirmRoutes struct{ f *authFixture }

func (x testConfirmRoutes) Routes(r httpapi.Router) {
	r.Handle("POST /test-confirm", httpapi.Admin, func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Password string `json:"password"`
		}
		if err := readAuthJSON(r, &req); err != nil {
			return err
		}
		if err := x.f.ConfirmPassword(w, r, req.Password, "test_operation", "password"); err != nil {
			return err
		}
		w.WriteHeader(204)
		return nil
	})
}

func TestPurgeExpiredSessionsAndAttempts(t *testing.T) {
	f := fixture(t)
	expectStatus(t, f.request("POST", "/auth/setup", setupRequest, nil, nil), 201)
	now := time.Now()
	err := f.DB.Tx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE sessions SET expires_at=?`, store.Millis(now.Add(-time.Second))); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO login_attempts(ip,success,created_at) VALUES ('old',0,?),('fresh',0,?)`, store.Millis(now.Add(-25*time.Hour)), store.Millis(now))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.purge(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	for q, want := range map[string]int{`SELECT count(*) FROM sessions`: 0, `SELECT count(*) FROM login_attempts WHERE ip='old'`: 0, `SELECT count(*) FROM login_attempts WHERE ip='fresh'`: 1} {
		var n int
		if err := f.DB.QueryRowContext(t.Context(), q).Scan(&n); err != nil || n != want {
			t.Fatal(q, n, err)
		}
	}
}
