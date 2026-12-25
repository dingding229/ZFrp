package auth

import (
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

func (m *Module) changePassword(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Current string `json:"current_password"`
		New     string `json:"new_password"`
	}
	if err := readAuthJSON(r, &body); err != nil {
		return err
	}
	if err := validPassword("new_password", body.New); err != nil {
		return err
	}
	attempt, err := m.reserveAttempt(w, r, "")
	if err != nil {
		return err
	}
	defer attempt.release(r.Context())
	a, err := m.confirmPassword(w, r, attempt, body.Current, "current_password", "auth.password_change")
	if err != nil {
		return err
	}
	ctx := r.Context()
	if err := m.acquireForRequest(w, r); err != nil {
		return err
	}
	hash := hashPassword(body.New)
	m.releasePassword()
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := confirmedAdmin(ctx, tx, a); err != nil {
			return err
		}
		now := store.Millis(time.Now())
		if _, err := tx.ExecContext(ctx, `UPDATE admin SET password_hash = ?, password_changed_at = ?, updated_at = ?,
			totp_pending_enc = NULL, totp_pending_session_id = NULL, totp_pending_until = NULL WHERE id = 1`, hash, now, now); err != nil {
			return err
		}
		if err := revokeOtherRows(ctx, tx); err != nil {
			return err
		}
		return m.Record(ctx, tx, AuditEntry{Actor: "admin", Action: "auth.password_change", TargetType: "admin"})
	})
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func credentialField(field, code, message string) error {
	return apierr.Validation(apierr.FieldError{Field: field, Code: code, Message: message})
}

// ConfirmPassword 在受管理员会话保护的请求中确认当前密码，不授予新权限。
func (m *Module) ConfirmPassword(w http.ResponseWriter, r *http.Request, password string) error {
	ctx := r.Context()
	if err := sessionActive(ctx, m.DB); err != nil {
		return err
	}
	a, err := m.reserveAttempt(w, r, "")
	if err != nil {
		return err
	}
	defer a.release(ctx)
	before, err := m.confirmPassword(w, r, a, password, "password", "auth.password_confirm")
	if err != nil {
		return err
	}
	after, err := readAdmin(ctx, m.DB)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && before != after) {
		return apierr.Unauthorized()
	}
	if err != nil {
		return err
	}
	return sessionActive(ctx, m.DB)
}
