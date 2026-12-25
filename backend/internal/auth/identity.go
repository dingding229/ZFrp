package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"errors"
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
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
	initialized, err := m.initialized(ctx)
	if err == nil && !initialized && m.generatedSetupCode && m.Log != nil {
		m.Log.Info("请使用此一次性初始化码创建管理员", "initialization_code", m.setupCode)
	}
	return err
}

func (m *Module) initialized(ctx context.Context) (bool, error) {
	var found bool
	err := m.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM admin WHERE id = 1)`).Scan(&found)
	return found, err
}

func (m *Module) setupStatus(w http.ResponseWriter, r *http.Request) error {
	found, err := m.initialized(r.Context())
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, map[string]bool{"initialized": found})
}

func readAuthJSON(r *http.Request, dst any) error {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return apierr.New(http.StatusUnsupportedMediaType, "unsupported_media_type", "请求须使用 application/json")
	}
	return httpapi.ReadJSON(r, dst)
}

func (m *Module) setup(w http.ResponseWriter, r *http.Request) error {
	if err := browserWrite(r); err != nil {
		return err
	}
	var body struct {
		SetupToken string `json:"setup_token"`
		Username   string `json:"username"`
		Password   string `json:"password"`
	}
	if err := readAuthJSON(r, &body); err != nil {
		return err
	}
	got, want := sha256.Sum256([]byte(body.SetupToken)), sha256.Sum256([]byte(m.setupCode))
	if m.setupCode == "" || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
		return apierr.New(http.StatusForbidden, "invalid_setup_token", "初始化码无效")
	}
	if strings.TrimSpace(body.Username) == "" || utf8.RuneCountInString(body.Username) > 64 {
		return fieldError("username", "用户名须为 1–64 字符且不能仅含空白")
	}
	if err := validPassword("password", body.Password); err != nil {
		return err
	}
	ctx := r.Context()
	if err := m.acquirePassword(ctx); err != nil {
		return err
	}
	hash := hashPassword(body.Password)
	m.releasePassword()
	var session issuedSession
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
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
	writeCookie(w, r, session.token, session.expires)
	return httpapi.WriteJSON(w, http.StatusCreated, profile{body.Username, false, session.expires})
}

func invalidCredentials() error {
	return apierr.New(http.StatusUnauthorized, "invalid_credentials", "用户名或密码错误")
}

func (m *Module) login(w http.ResponseWriter, r *http.Request) error {
	if err := browserWrite(r); err != nil {
		return err
	}
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
		TOTPCode string `json:"totp_code"`
	}
	if err := readAuthJSON(r, &body); err != nil {
		return err
	}
	ctx := r.Context()
	a, err := readAdmin(ctx, m.DB)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := m.acquirePassword(ctx); err != nil {
		return err
	}
	claimed, actual := sha256.Sum256([]byte(body.Username)), sha256.Sum256([]byte(a.username))
	matched := subtle.ConstantTimeCompare(claimed[:], actual[:]) & checkPassword(a.hash, body.Password)
	m.releasePassword()
	var session issuedSession
	var rejected error
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		current, err := readAdmin(ctx, tx)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if matched != 1 || current != a {
			rejected = invalidCredentials()
			return m.Record(ctx, tx, AuditEntry{Actor: "admin", Action: "auth.login", Failed: true})
		}
		if current.totp {
			// 在验证码验证上线前，已启用两步验证的数据库必须拒绝登录。
			rejected = apierr.New(http.StatusUnauthorized, "totp_required", "需要两步验证码")
			return nil
		}
		session, err = issueSession(r, tx)
		if err != nil {
			return err
		}
		return m.Record(ctx, tx, AuditEntry{Actor: "admin", Action: "auth.login", TargetType: "session", TargetID: session.id})
	})
	if err != nil {
		return err
	}
	if rejected != nil {
		return rejected
	}
	writeCookie(w, r, session.token, session.expires)
	return httpapi.WriteJSON(w, http.StatusOK, profile{a.username, a.totp, session.expires})
}
