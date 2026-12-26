package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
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

func (m *Module) writeCookie(w http.ResponseWriter, r *http.Request, token string, expires time.Time) {
	secure := r.TLS != nil
	if m.PublicURL != nil {
		secure = m.PublicURL.Scheme == "https"
	}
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
	hash, ok := cookieHash(r)
	if !ok {
		return p, apierr.Unauthorized()
	}
	ctx := r.Context()
	now := time.Now()
	var sid string
	var seen int64
	err := m.DB.QueryRowContext(ctx, `SELECT id, last_seen_at FROM sessions WHERE token_hash = ? AND expires_at > ? AND EXISTS (SELECT 1 FROM admin WHERE id = 1)`, hash[:], store.Millis(now)).Scan(&sid, &seen)
	if errors.Is(err, sql.ErrNoRows) {
		return p, apierr.Unauthorized()
	}
	if err != nil {
		return p, err
	}
	cut := store.Millis(now.Add(-time.Minute))
	if seen <= cut {
		// 最后活动时间仅作展示。写入失败（如磁盘满）不应阻止已认证的读取。
		if _, err := m.DB.ExecContext(ctx, `UPDATE sessions SET last_seen_at = ? WHERE id = ? AND last_seen_at <= ?`, store.Millis(now), sid, cut); err != nil && ctx.Err() == nil && m.Log != nil {
			prev := m.lastSeenWarning.Load()
			if (prev <= cut || prev > store.Millis(now)) && m.lastSeenWarning.CompareAndSwap(prev, store.Millis(now)) {
				m.Log.WarnContext(ctx, "无法更新会话最后活动时间")
			}
		}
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

// SessionValid 供已认证的长连接按会话 ID 复查，不认证新请求，也不更新最后活动时间。
func (m *Module) SessionValid(ctx context.Context, sessionID string) (bool, error) {
	return sessionStillValid(ctx, m.DB, sessionID)
}

func sessionStillValid(ctx context.Context, q store.Querier, sid string) (bool, error) {
	var exists bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sessions WHERE id = ? AND expires_at > ?
		AND EXISTS (SELECT 1 FROM admin WHERE id = 1))`, sid, store.Millis(time.Now())).Scan(&exists)
	return exists, err
}

func sessionActive(ctx context.Context, q store.Querier) error {
	exists, err := sessionStillValid(ctx, q, httpapi.PrincipalFrom(ctx).SessionID)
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
	var revoked []string
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if err := sessionActive(ctx, tx); err != nil {
			return err
		}
		var err error
		if others {
			revoked, err = revokeOtherRows(ctx, tx)
		} else {
			revoked, err = deleteSessions(ctx, tx, `id = ? AND expires_at > ?`, target, store.Millis(time.Now()))
		}
		if err != nil {
			return err
		}
		if !others && len(revoked) == 0 {
			return apierr.NotFound("会话")
		}
		return m.Record(ctx, tx, AuditEntry{Actor: "admin", Action: action, TargetType: "session", TargetID: target})
	})
	if err != nil {
		return err
	}
	m.notifyRevoked(revoked)
	if target == current {
		m.writeCookie(w, r, "", time.Time{})
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// The predicate comes only from call sites, never from the request.
func deleteSessions(ctx context.Context, q store.Querier, predicate string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, `DELETE FROM sessions WHERE `+predicate+` RETURNING id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			return nil, err
		}
		ids = append(ids, sid)
	}
	return ids, rows.Err()
}

func revokeOtherRows(ctx context.Context, tx *sql.Tx) ([]string, error) {
	return deleteSessions(ctx, tx, `id <> ?`, httpapi.PrincipalFrom(ctx).SessionID)
}

func (m *Module) notifyRevoked(ids []string) {
	if len(ids) != 0 && m.SessionsRevoked != nil {
		m.SessionsRevoked(ids)
	}
}
