package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const authBody = 4096

type profile struct {
	Username    string    `json:"username"`
	TOTPEnabled bool      `json:"totp_enabled"`
	ExpiresAt   time.Time `json:"session_expires_at"`
}

type administrator struct {
	username string
	hash     string
	totp     bool
}

func readAdmin(ctx context.Context, q store.Querier) (administrator, error) {
	var a administrator
	err := q.QueryRowContext(ctx, `SELECT username, password_hash, totp_enabled FROM admin WHERE id = 1`).Scan(&a.username, &a.hash, &a.totp)
	return a, err
}

// Run 在空数据库首次启动时输出随机初始化码，不回显用户配置的码。
func (m *Module) Run(ctx context.Context) error {
	if err := m.announceSetup(ctx, os.Stdout); err != nil {
		return err
	}
	cleanup := time.NewTicker(time.Hour)
	defer cleanup.Stop()
	summary := time.NewTicker(time.Minute)
	defer summary.Stop()
	purge := func() {
		if err := m.purge(ctx, time.Now()); err != nil && ctx.Err() == nil && m.Log != nil {
			m.Log.Warn("清理过期鉴权状态失败", "error", err)
		}
	}
	purge()
	for {
		select {
		case <-ctx.Done():
			final, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer cancel()
			_ = m.flushThrottle(final)
			return nil
		case <-cleanup.C:
			purge()
		case <-summary.C:
			if err := m.flushThrottle(ctx); err != nil && ctx.Err() == nil && m.Log != nil {
				m.Log.Warn("写入鉴权失败汇总失败", "error", err)
			}
		}
	}
}

func (m *Module) announceSetup(ctx context.Context, out io.Writer) error {
	initialized, err := m.Initialized(ctx)
	if err != nil || initialized {
		return err
	}
	if !m.validSetupCode() {
		return errors.New("面板未初始化：ZFRP_SETUP_TOKEN 须为至少 16 字符的高熵随机值，或留空自动生成")
	}
	if m.generatedSetupCode {
		_, err = fmt.Fprintln(out, "请使用此一次性初始化码创建管理员：", m.setupCode)
	}
	return err
}

func (m *Module) validSetupCode() bool {
	return utf8.RuneCountInString(m.setupCode) >= 16 && strings.TrimSpace(m.setupCode) == m.setupCode
}

// Initialized reports whether the panel has an administrator.
func (m *Module) Initialized(ctx context.Context) (bool, error) {
	var found bool
	err := m.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM admin WHERE id = 1)`).Scan(&found)
	return found, err
}

func (m *Module) setupStatus(w http.ResponseWriter, r *http.Request) error {
	found, err := m.Initialized(r.Context())
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, map[string]bool{"initialized": found})
}

func readAuthJSON(r *http.Request, dst any) error {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return apierr.BadRequest("请求须使用 application/json")
	}
	return httpapi.ReadJSON(r, dst)
}

func (m *Module) setup(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		SetupToken string `json:"setup_token"`
		Username   string `json:"username"`
		Password   string `json:"password"`
	}
	if err := readAuthJSON(r, &body); err != nil {
		return err
	}
	attempt, err := m.reserveAttempt(w, r, "setup")
	if err != nil {
		return err
	}
	defer attempt.release(r.Context())
	got, want := sha256.Sum256([]byte(body.SetupToken)), sha256.Sum256([]byte(m.setupCode))
	if !m.validSetupCode() || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
		return m.auditedRejection(r.Context(), attempt, "auth.setup", apierr.New(http.StatusForbidden, "invalid_setup_token", "初始化码无效"))
	}
	if strings.TrimSpace(body.Username) == "" || utf8.RuneCountInString(body.Username) > 64 {
		return fieldError("username", "用户名须为 1–64 字符且不能仅含空白")
	}
	if err := validPassword("password", body.Password); err != nil {
		return err
	}
	ctx := r.Context()
	if err := m.acquireForRequest(w, r); err != nil {
		return err
	}
	hash := hashPassword(body.Password)
	m.releasePassword()
	var session issuedSession
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		now := store.Millis(time.Now())
		res, err := tx.ExecContext(ctx, `INSERT INTO admin (id, username, password_hash, password_changed_at, created_at, updated_at)
			VALUES (1, ?, ?, ?, ?, ?) ON CONFLICT (id) DO NOTHING`, body.Username, hash, now, now, now)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return apierr.Conflict("already_initialized", "管理员已初始化")
		}
		session, err = issueSession(r, tx)
		if err != nil {
			return err
		}
		return m.Record(ctx, tx, AuditEntry{Actor: "admin", Action: "auth.setup", TargetType: "admin"})
	})
	if err != nil {
		return err
	}
	m.writeCookie(w, r, session.token, session.expires)
	return httpapi.WriteJSON(w, http.StatusCreated, profile{body.Username, false, session.expires})
}

func invalidCredentials() error {
	return apierr.New(http.StatusUnauthorized, "invalid_credentials", "用户名或密码错误")
}

func (m *Module) login(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
		TOTPCode string `json:"totp_code"`
	}
	if err := readAuthJSON(r, &body); err != nil {
		return err
	}
	ctx := r.Context()
	source := sourceKey(httpapi.ClientIP(ctx))
	challengeKey := "challenge:" + source
	if body.TOTPCode == "" {
		window, err := attemptBlock(ctx, m.DB, challengeKey, time.Now())
		if err != nil {
			return err
		}
		if window > 0 {
			return m.denyAttempt(w, source, window)
		}
	}
	attempt, err := m.reserveWithFactor(w, r, "", body.TOTPCode)
	if err != nil {
		return err
	}
	defer attempt.release(ctx)
	a, err := readAdmin(ctx, m.DB)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := m.acquireForRequest(w, r); err != nil {
		return err
	}
	claimed, actual := sha256.Sum256([]byte(body.Username)), sha256.Sum256([]byte(a.username))
	matched := subtle.ConstantTimeCompare(claimed[:], actual[:]) & m.passwordCheck(a.hash, body.Password)
	m.releasePassword()
	if matched != 1 {
		if m.Bus != nil {
			m.Bus.Publish(events.LoginFailed, "", nil)
		}
		return m.auditedRejection(ctx, attempt, "auth.login", invalidCredentials())
	}
	if err := ctx.Err(); err != nil {
		return m.auditedRejection(ctx, attempt, "auth.login_abandoned", err)
	}
	var session issuedSession
	var rejected error
	var omitted bool
	var wait time.Duration
	var factorWait bool
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		current, err := readAdmin(ctx, tx)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		fail := func(action string, failure error, count bool) error {
			rejected = failure
			if count {
				if err := attempt.retain(ctx, tx); err != nil {
					return err
				}
			}
			var err error
			omitted, err = m.recordAuthFailure(ctx, tx, action)
			return err
		}
		if current != a {
			rejected = invalidCredentials()
			return nil
		}
		detail := map[string]any{}
		if current.totp {
			if body.TOTPCode == "" {
				now := time.Now()
				wait, err = attemptBlock(ctx, tx, challengeKey, now)
				if err != nil || wait > 0 {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO login_attempts(ip,success,created_at) VALUES(?,0,?)`, challengeKey, store.Millis(now)); err != nil {
					return err
				}
				return fail("auth.login_challenge", apierr.New(http.StatusUnauthorized, "totp_required", "需要两步验证码"), false)
			}
			factor, delay, err := m.verifyFactor(ctx, tx, body.TOTPCode)
			wait, factorWait = delay, delay > 0
			if err != nil || wait > 0 {
				return err
			}
			if factor == "" {
				return fail("auth.login", invalidFactor(), true)
			}
			detail["factor"] = factor
		}
		session, err = issueSession(r, tx)
		if err != nil {
			return err
		}
		return m.Record(ctx, tx, AuditEntry{Actor: "admin", Action: "auth.login", TargetType: "session", TargetID: session.id, Detail: detail})
	})
	if err != nil {
		if ctx.Err() != nil && !attempt.kept {
			return m.auditedRejection(ctx, attempt, "auth.login_abandoned", ctx.Err())
		}
		return err
	}
	if factorWait {
		return m.chargeFactorWait(w, r, attempt, wait)
	}
	if wait > 0 {
		return m.denyAttempt(w, source, wait)
	}
	if rejected != nil {
		attempt.settled = attempt.kept
		if omitted {
			m.throttle.note(source, false)
		}
		if attempt.kept && m.Bus != nil {
			m.Bus.Publish(events.LoginFailed, "", nil)
		}
		return rejected
	}
	m.writeCookie(w, r, session.token, session.expires)
	return httpapi.WriteJSON(w, http.StatusOK, profile{a.username, a.totp, session.expires})
}
