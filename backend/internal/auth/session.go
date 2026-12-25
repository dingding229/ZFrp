package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/id"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const cookieName = "zfrp_session"
const sessionLifetime = 7 * 24 * time.Hour

var tokenEncoding = base64.RawURLEncoding.Strict()

func randomToken(length int) string {
	b := make([]byte, length)
	rand.Read(b)
	return tokenEncoding.EncodeToString(b)
}

// browserWrite 补充入口的 CrossOriginProtection，并保护 WebSocket 升级。
// 非浏览器客户端可以省略浏览器请求头。
func browserWrite(r *http.Request) error {
	fetchSite := r.Header.Get("Sec-Fetch-Site")
	if fetchSite != "" && fetchSite != "same-origin" && fetchSite != "none" {
		return apierr.New(http.StatusForbidden, "cross_origin_denied", "拒绝跨站请求")
	}
	if origins := r.Header.Values("Origin"); len(origins) != 0 {
		if len(origins) != 1 || originScheme(r) == "" {
			message := "拒绝跨站请求"
			if fetchSite == "same-origin" {
				message = "请求地址与面板 Host 不匹配；请确认反向代理保留原始 Host（含非默认端口）"
			}
			return apierr.New(http.StatusForbidden, "cross_origin_denied", message)
		}
	}
	return nil
}

func originScheme(r *http.Request) string {
	u, err := url.Parse(r.Header.Get("Origin"))
	if err != nil || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || strings.Contains(r.Header.Get("Origin"), "#") ||
		(u.Scheme != "http" && u.Scheme != "https") || (r.TLS != nil && u.Scheme != "https") {
		return ""
	}
	host, err := url.Parse(u.Scheme + "://" + r.Host)
	if err != nil || host.Host != r.Host || host.User != nil || host.Hostname() == "" ||
		!strings.EqualFold(host.Hostname(), u.Hostname()) || originPort(host) != originPort(u) {
		return ""
	}
	return u.Scheme
}

func originPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

func writeCookie(w http.ResponseWriter, r *http.Request, token string, expires time.Time) {
	// TLS 终止在代理上时，浏览器 POST 自带同源的 HTTPS Origin；不信任转发头。
	secure := r.TLS != nil || originScheme(r) == "https"
	maxAge := int(sessionLifetime.Seconds())
	if token == "" {
		expires, maxAge = time.Unix(0, 0).UTC(), -1
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: token, Path: "/", Expires: expires,
		MaxAge: maxAge, Secure: secure, HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

func cookieHash(r *http.Request) ([32]byte, bool) {
	cookies := r.CookiesNamed(cookieName)
	if len(cookies) != 1 || len(cookies[0].Value) != tokenEncoding.EncodedLen(32) {
		return [32]byte{}, false
	}
	token := cookies[0].Value
	if _, err := tokenEncoding.DecodeString(token); err != nil {
		return [32]byte{}, false
	}
	return sha256.Sum256([]byte(token)), true
}

type issuedSession struct {
	id, token string
	expires   time.Time
}

func issueSession(r *http.Request, q store.Querier) (issuedSession, error) {
	ctx := r.Context()
	now := time.Now().UTC()
	s := issuedSession{id.New(id.Session), randomToken(32), now.Add(sessionLifetime).Truncate(time.Second)}
	hash := sha256.Sum256([]byte(s.token))
	if old, ok := cookieHash(r); ok {
		if _, err := q.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, old[:]); err != nil {
			return issuedSession{}, err
		}
	}
	_, err := q.ExecContext(ctx, `INSERT INTO sessions (id, token_hash, ip, user_agent, created_at, last_seen_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, s.id, hash[:], httpapi.ClientIP(ctx), userAgent(r), store.Millis(now), store.Millis(now), store.Millis(s.expires))
	return s, err
}

func userAgent(r *http.Request) string {
	s := r.UserAgent()
	if len(s) > 512 {
		s = s[:512]
	}
	return strings.ToValidUTF8(s, "")
}

func (m *Module) AuthenticateAdmin(r *http.Request) (httpapi.Principal, error) {
	var p httpapi.Principal
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions || strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		if err := browserWrite(r); err != nil {
			return p, err
		}
	}
	hash, ok := cookieHash(r)
	if !ok {
		return p, apierr.Unauthorized()
	}
	ctx := r.Context()
	now := time.Now()
	var sid string
	var seen int64
	err := m.DB.QueryRowContext(ctx, `SELECT id, last_seen_at FROM sessions WHERE token_hash = ? AND expires_at > ?`, hash[:], store.Millis(now)).Scan(&sid, &seen)
	if errors.Is(err, sql.ErrNoRows) {
		return p, apierr.Unauthorized()
	}
	if err != nil {
		return p, err
	}
	cut := store.Millis(now.Add(-time.Minute))
	if seen <= cut {
		// 最后活动时间仅作展示。写入失败（如磁盘满）不应阻止已认证的读取。
		_, _ = m.DB.ExecContext(ctx, `UPDATE sessions SET last_seen_at = ? WHERE id = ? AND last_seen_at <= ?`, store.Millis(now), sid, cut)
	}
	return httpapi.Principal{SessionID: sid}, nil
}

func (m *Module) me(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	var p profile
	var expires int64
	err := m.DB.QueryRowContext(ctx, `SELECT a.username, a.totp_enabled, s.expires_at FROM admin a JOIN sessions s
		WHERE a.id = 1 AND s.id = ? AND s.expires_at > ?`, httpapi.PrincipalFrom(ctx).SessionID, store.Millis(time.Now())).Scan(&p.Username, &p.TOTPEnabled, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return apierr.Unauthorized()
	}
	if err != nil {
		return err
	}
	p.ExpiresAt = store.FromMillis(expires)
	return httpapi.WriteJSON(w, http.StatusOK, p)
}

type sessionView struct {
	ID         string    `json:"id"`
	Current    bool      `json:"current"`
	IP         string    `json:"ip"`
	UserAgent  string    `json:"user_agent"`
	CreatedAt  time.Time `json:"created_at"`
	LastSeenAt time.Time `json:"last_seen_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

func (m *Module) listSessions(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	rows, err := m.DB.QueryContext(ctx, `SELECT id, ip, user_agent, created_at, last_seen_at, expires_at
		FROM sessions WHERE expires_at > ? ORDER BY created_at DESC, id DESC`, store.Millis(time.Now()))
	if err != nil {
		return err
	}
	defer rows.Close()
	items := make([]sessionView, 0)
	for rows.Next() {
		var s sessionView
		var created, last, expires int64
		if err := rows.Scan(&s.ID, &s.IP, &s.UserAgent, &created, &last, &expires); err != nil {
			return err
		}
		s.Current = s.ID == httpapi.PrincipalFrom(ctx).SessionID
		s.CreatedAt, s.LastSeenAt, s.ExpiresAt = store.FromMillis(created), store.FromMillis(last), store.FromMillis(expires)
		items = append(items, s)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

func sessionActive(ctx context.Context, q store.Querier) error {
	var exists bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sessions WHERE id = ? AND expires_at > ?)`,
		httpapi.PrincipalFrom(ctx).SessionID, store.Millis(time.Now())).Scan(&exists)
	if err != nil {
		return err
	}
	if !exists {
		return apierr.Unauthorized()
	}
	return nil
}

func (m *Module) logout(w http.ResponseWriter, r *http.Request) error {
	return m.revoke(w, r, httpapi.PrincipalFrom(r.Context()).SessionID, "auth.logout", false)
}

func (m *Module) revokeSession(w http.ResponseWriter, r *http.Request) error {
	return m.revoke(w, r, r.PathValue("id"), "auth.session_revoke", false)
}

func (m *Module) revokeOtherSessions(w http.ResponseWriter, r *http.Request) error {
	return m.revoke(w, r, "", "auth.sessions_revoke_others", true)
}

func (m *Module) revoke(w http.ResponseWriter, r *http.Request, target, action string, others bool) error {
	ctx := r.Context()
	current := httpapi.PrincipalFrom(ctx).SessionID
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if err := sessionActive(ctx, tx); err != nil {
			return err
		}
		if others {
			if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id <> ?`, current); err != nil {
				return err
			}
		} else {
			res, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = ? AND expires_at > ?`, target, store.Millis(time.Now()))
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				return apierr.NotFound("会话")
			}
		}
		return m.Record(ctx, tx, AuditEntry{Actor: "admin", Action: action, TargetType: "session", TargetID: target})
	})
	if err != nil {
		return err
	}
	if target == current {
		writeCookie(w, r, "", time.Time{})
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
