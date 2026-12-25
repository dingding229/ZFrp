package auth

import (
	"database/sql"
	"net/http"
	"time"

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
	attempt, err := m.reserveAttempt(w, r)
	if err != nil {
		return err
	}
	a, err := m.confirmPassword(w, r, body.Current)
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
		if err := acceptAttempt(ctx, tx, attempt); err != nil {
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
