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
	hits := 0
	f.passwordCheck = func(hash, password string) int { hits++; return checkPassword(hash, password) }
	for range maxFailures + 3 {
		w := f.request("POST", "/auth/login", loginWithFactor(good), nil, remote("198.51.100.103"))
		expectStatus(t, w, 429)
		if !strings.Contains(w.Body.String(), "恢复码") {
			t.Fatal(w.Body.String())
		}
	}
	if hits != maxFailures {
		t.Fatalf("backoff probes reached password verification %d times", hits)
	}
	f.passwordCheck = checkPassword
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
	r.Handle("POST /test-confirm-sensitive", httpapi.Admin, func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Password string `json:"admin_password"`
			Code     string `json:"totp_code"`
		}
		if err := readAuthJSON(r, &req); err != nil {
			return err
		}
		if err := x.f.ConfirmSensitiveOperation(w, r, req.Password, req.Code, "test.restore", "admin_password", "totp_code"); err != nil {
			return err
		}
		w.WriteHeader(204)
		return nil
	})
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
		if _, err := tx.Exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i < 16001)
			INSERT INTO login_attempts(ip,success,created_at) SELECT 'old',0,? FROM n`, store.Millis(now.Add(-25*time.Hour))); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO login_attempts(ip,success,created_at) VALUES ('fresh',0,?)`, store.Millis(now))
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

func TestCanceledLoginDuringPasswordVerificationIsAccounted(t *testing.T) {
	f := fixture(t)
	expectStatus(t, f.request("POST", "/auth/setup", setupRequest, nil, nil), 201)
	sub := f.Bus.Subscribe(8)
	defer sub.Close()
	started, finish, stop := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer close(stop)
	f.passwordCheck = func(hash, password string) int {
		select {
		case started <- struct{}{}:
		case <-stop:
			return 0
		}
		select {
		case <-finish:
			return checkPassword(hash, password)
		case <-stop:
			return 0
		}
	}
	serverContexts := make(chan context.Context, 1)
	issued := make(chan bool, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverContexts <- r.Context()
		f.handler.ServeHTTP(w, r)
		issued <- len(w.Header().Values("Set-Cookie")) > 0
	}))
	t.Cleanup(srv.Close)
	await := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal(what)
		}
	}
	for i := range maxFailures {
		body := strings.Replace(loginRequest, "fictional long password", "incorrect", 1)
		if i == maxFailures-1 {
			body = loginRequest
		}
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		req, err := http.NewRequestWithContext(ctx, "POST", srv.URL+httpapi.Prefix+"/auth/login", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		clientDone := make(chan struct{})
		go func() {
			defer close(clientDone)
			if res, err := srv.Client().Do(req); err == nil {
				_ = res.Body.Close()
			}
		}()
		await(started, "password verifier did not start")
		serverCtx := <-serverContexts
		cancel()
		await(clientDone, "test client did not disconnect")
		await(serverCtx.Done(), "connection loss did not cancel the server request")
		finish <- struct{}{}
		select {
		case cookie := <-issued:
			if cookie {
				t.Fatal("canceled login issued a session")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("handler did not finish")
		}
	}
	f.passwordCheck = checkPassword
	expectStatus(t, f.request("POST", "/auth/login", loginRequest, nil, remote("127.0.0.1")), 429)
	var failures, audits int
	if err := f.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM login_attempts WHERE reserved_until IS NULL`).Scan(&failures); err != nil || failures != maxFailures {
		t.Fatal(failures, err)
	}
	if err := f.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM audit_logs WHERE action='auth.login' AND result='failure'`).Scan(&audits); err != nil || audits != perSourceFailureAuditLimit {
		t.Fatal(audits, err)
	}
	if len(sub.C) != maxFailures-1 {
		t.Fatalf("wrong-password events: %d", len(sub.C))
	}
}

func TestConfirmationAPISuccessAndRaceWithSessionOrPasswordChange(t *testing.T) {
	for _, change := range []string{"", `DELETE FROM sessions`, `UPDATE admin SET password_hash='rotated'`} {
		t.Run(change, func(t *testing.T) {
			f := fixture(t)
			w := f.request("POST", "/auth/setup", setupRequest, nil, nil)
			expectStatus(t, w, 201)
			cookie := findCookie(t, w)
			h, err := httpapi.New(httpapi.Options{Log: f.Log, Ready: f.DB.PingContext, AdminAuth: f, AgentAuth: f, Modules: []httpapi.Module{testConfirmRoutes{f}}})
			if err != nil {
				t.Fatal(err)
			}
			f.handler = h
			body := `{"password":"fictional long password"}`
			expectStatus(t, f.request("POST", "/test-confirm", body, nil, nil), 401)
			if change == "" {
				expectStatus(t, f.request("POST", "/test-confirm", body, cookie, nil), 204)
				return
			}
			f.passwordCheck = func(hash, password string) int {
				match := checkPassword(hash, password)
				if _, err := f.DB.ExecContext(t.Context(), change); err != nil {
					t.Fatal(err)
				}
				return match
			}
			w = f.request("POST", "/test-confirm", body, cookie, nil)
			expectStatus(t, w, 401)
			if !strings.Contains(w.Body.String(), `"code":"unauthorized"`) {
				t.Fatal(w.Body.String())
			}
		})
	}
}

func TestSensitiveConfirmationUsesEnabledFactorAndSharesReplay(t *testing.T) {
	f := fixture(t)
	now := time.Unix(1_700_000_010, 0)
	f.totpClock = func() time.Time { return now }
	w := f.request("POST", "/auth/setup", setupRequest, nil, nil)
	expectStatus(t, w, 201)
	cookie := findCookie(t, w)
	h, err := httpapi.New(httpapi.Options{Log: f.Log, Ready: f.DB.PingContext, AdminAuth: f, AgentAuth: f, Modules: []httpapi.Module{f, testConfirmRoutes{f}}})
	if err != nil {
		t.Fatal(err)
	}
	f.handler = h
	confirm := func(pass, code string) *httptest.ResponseRecorder {
		return f.request("POST", "/test-confirm-sensitive", fmt.Sprintf(`{"admin_password":%q,"totp_code":%q}`, pass, code), cookie, nil)
	}
	const password = "fictional long password"
	expectStatus(t, confirm(password, ""), 204)
	w = f.request("POST", "/auth/totp/setup", `{"password":"fictional long password"}`, cookie, nil)
	expectStatus(t, w, 200)
	key, err := totpEncoding.DecodeString(readReply[map[string]string](t, w.Body.Bytes())["secret"])
	if err != nil {
		t.Fatal(err)
	}
	w = f.request("POST", "/auth/totp/enable", fmt.Sprintf(`{"code":%q}`, totpAt(key, now.Unix()/totpStep)), cookie, nil)
	expectStatus(t, w, 200)
	req := readReply[struct{ Codes []string }](t, w.Body.Bytes())
	requireField(t, confirm("wrong", ""), "admin_password", "invalid_credentials")
	requireField(t, confirm(password, ""), "totp_code", "totp_required")
	now = now.Add(30 * time.Second)
	code := totpAt(key, now.Unix()/totpStep)
	expectStatus(t, confirm(password, code), 204)
	expectStatus(t, f.request("POST", "/auth/login", loginWithFactor(code), nil, nil), 401)
	// 使用有效恢复码可在已开启的全局退避中完成同一项操作。
	if _, err := f.DB.ExecContext(t.Context(), `INSERT INTO auth_totp_backoff(id,failures,last_failure_at,retry_at) VALUES(1,8,?,?) ON CONFLICT(id) DO UPDATE SET failures=8,last_failure_at=excluded.last_failure_at,retry_at=excluded.retry_at`, time.Now().UnixMilli(), time.Now().Add(time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, confirm(password, code), 429)
	expectStatus(t, confirm(password, req.Codes[0]), 204)
	requireField(t, confirm(password, req.Codes[0]), "totp_code", "invalid_totp")
}

func TestFactorBackoffIdleAndClockRollback(t *testing.T) {
	f := fixture(t)
	now := time.Unix(1_700_000_010, 0)
	if _, err := f.DB.ExecContext(t.Context(), `INSERT INTO auth_totp_backoff(id,failures,last_failure_at,retry_at) VALUES(1,8,?,?)`, now.Add(time.Hour).UnixMilli(), now.Add(time.Hour+time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	b, err := readFactorBackoff(t.Context(), f.DB, now)
	if err != nil || b.delay(now) != time.Minute || b.last != now.UnixMilli() {
		t.Fatal(b, err)
	}
	next := now.Add(20 * time.Second)
	b, err = readFactorBackoff(t.Context(), f.DB, next)
	if err != nil || b.delay(next) != 40*time.Second {
		t.Fatal(b, err)
	}
	next = now.Add(factorIdleReset + time.Second)
	b, err = readFactorBackoff(t.Context(), f.DB, next)
	if err != nil || b.failures != 0 || b.delay(next) != 0 {
		t.Fatal(b, err)
	}
}
