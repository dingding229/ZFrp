package auth

import (
	"database/sql"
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
	var revoked []string
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := confirmedAdmin(ctx, tx, a); err != nil {
			return err
		}
		now := store.Millis(time.Now())
		if _, err := tx.ExecContext(ctx, `UPDATE admin SET password_hash = ?, password_changed_at = ?, updated_at = ?,
			totp_pending_enc = NULL, totp_pending_session_id = NULL, totp_pending_until = NULL WHERE id = 1`, hash, now, now); err != nil {
			return err
		}
		if ids, err := revokeOtherRows(ctx, tx); err != nil {
			return err
		} else {
			revoked = ids
		}
		return m.Record(ctx, tx, AuditEntry{Actor: "admin", Action: "auth.password_change", TargetType: "admin"})
	})
	if err != nil {
		return err
	}
	m.notifyRevoked(revoked)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func credentialField(field, code, message string) error {
	return apierr.Validation(apierr.FieldError{Field: field, Code: code, Message: message})
}

// ConfirmPassword 确认当前密码，不授予新权限。action 与 passwordField 必须由调用方传入固定值。
func (m *Module) ConfirmPassword(w http.ResponseWriter, r *http.Request, password, action, passwordField string) error {
	return m.confirmOperation(w, r, password, "", action, passwordField, "", false)
}

// ConfirmSensitiveOperation 要求当前密码；开启两步验证时同时消费验证码或恢复码。
// 动作和字段名必须是调用方的常量；成功审计及业务事务由调用方负责。
func (m *Module) ConfirmSensitiveOperation(w http.ResponseWriter, r *http.Request, password, code, action, passwordField, codeField string) error {
	return m.confirmOperation(w, r, password, code, action, passwordField, codeField, true)
}

func (m *Module) confirmOperation(w http.ResponseWriter, r *http.Request, password, code, action, passwordField, codeField string, sensitive bool) error {
	ctx := r.Context()
	if err := sessionActive(ctx, m.DB); err != nil {
		return err
	}
	if !sensitive {
		code = ""
	}
	a, err := m.reserveWithFactor(w, r, "", code)
	if err != nil {
		return err
	}
	defer a.release(ctx)
	action = "auth.confirm." + action
	before, err := m.confirmPassword(w, r, a, password, passwordField, action)
	if err != nil {
		return err
	}
	var rejected error
	var wait time.Duration
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		current, err := confirmedAdmin(ctx, tx, before)
		if err != nil || !sensitive || !current.totp {
			return err
		}
		if code == "" {
			rejected = credentialField(codeField, "totp_required", "需要两步验证码或恢复码")
			return nil
		}
		factor, delay, err := m.verifyFactor(ctx, tx, code)
		wait = delay
		if err == nil && wait == 0 && factor == "" {
			rejected = credentialField(codeField, "invalid_totp", "验证码或恢复码无效")
		}
		return err
	})
	if err != nil {
		return err
	}
	if wait > 0 {
		return m.chargeFactorWait(w, r, a, wait)
	}
	if rejected != nil {
		return m.auditedRejection(ctx, a, action, rejected)
	}
	return nil
}
