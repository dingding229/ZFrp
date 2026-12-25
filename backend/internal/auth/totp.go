package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const (
	totpIssuedFor   = "ZFrp"
	totpAAD         = "admin.totp_secret:1"
	pendingAAD      = "admin.totp_pending:1"
	totpStep        = 30
	pendingLifetime = 10 * time.Minute
	recoveryCount   = 10
)

var totpEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

func invalidFactor() error {
	return apierr.New(http.StatusUnauthorized, "invalid_totp", "验证码或恢复码无效")
}

func (m *Module) factorTime() time.Time {
	if m.totpClock != nil {
		return m.totpClock()
	}
	return time.Now()
}

// RFC 6238 / RFC 4226：HMAC-SHA1、30 秒步长、6 位十进制。
func totpAt(secret []byte, step int64) string {
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(step))
	mac := hmac.New(sha1.New, secret)
	_, _ = mac.Write(counter[:])
	digest := mac.Sum(nil)
	offset := digest[len(digest)-1] & 0x0f
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(digest[offset:offset+4])&0x7fff_ffff)%1_000_000)
}

func matchTOTP(secret []byte, code string, now time.Time, lastStep int64) (int64, bool) {
	if len(code) != 6 {
		return 0, false
	}
	curr := now.Unix() / totpStep
	var best int64
	ok := false
	for step := curr - 1; step <= curr+1; step++ {
		matched := subtle.ConstantTimeCompare([]byte(code), []byte(totpAt(secret, step)))
		if matched == 1 && step > lastStep {
			best, ok = step, true
		}
	}
	return best, ok
}

// consumeFactor 与登录会话或停用操作在同一写事务中，不会发生并发重放。
func (m *Module) consumeFactor(ctx context.Context, tx *sql.Tx, code string, now time.Time) (bool, error) {
	if len(code) == tokenEncoding.EncodedLen(16) {
		if _, err := tokenEncoding.DecodeString(code); err != nil {
			return false, nil
		}
		hash := sha256.Sum256([]byte(code))
		return changed(tx.ExecContext(ctx, `UPDATE admin_recovery_codes SET used_at = ? WHERE code_hash = ? AND used_at IS NULL`, store.Millis(time.Now()), hash[:]))
	}
	if len(code) != 6 {
		return false, nil
	}
	var enc []byte
	var lastStep int64
	if err := tx.QueryRowContext(ctx, `SELECT totp_secret_enc, totp_last_step FROM admin WHERE id = 1`).Scan(&enc, &lastStep); err != nil {
		return false, err
	}
	key, err := m.Secrets.Open(totpAAD, enc)
	if err != nil {
		return false, err
	}
	defer clear(key)
	step, ok := matchTOTP(key, code, now, lastStep)
	if !ok {
		return false, nil
	}
	return changed(tx.ExecContext(ctx, `UPDATE admin SET totp_last_step = ? WHERE id = 1 AND totp_last_step < ?`, step, step))
}

// 全局退避仅覆盖可猜测的短验证码；高熵一次性恢复码可用于恢复访问。
func (m *Module) verifyFactor(ctx context.Context, tx *sql.Tx, code string) (string, time.Duration, error) {
	method := "totp"
	short := shortFactor(code)
	if len(code) == tokenEncoding.EncodedLen(16) {
		method = "recovery_code"
	}
	now := time.Now()
	var b factorBackoff
	var err error
	if short {
		b, err = readFactorBackoff(ctx, tx, now)
		if err != nil {
			return "", 0, err
		}
		if wait := b.delay(now); wait > 0 {
			return "", wait, nil
		}
	}
	ok, err := m.consumeFactor(ctx, tx, code, m.factorTime())
	if err != nil {
		return "", 0, err
	}
	if !ok {
		if short {
			err = b.fail(ctx, tx, now)
		}
		return "", 0, err
	}
	return method, 0, resetFactorBackoff(ctx, tx)
}

func changed(result sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n != 0, err
}

func totpConflict(enabled bool) error {
	if enabled {
		return apierr.Conflict("totp_already_enabled", "两步验证已开启")
	}
	return apierr.Conflict("totp_not_enabled", "两步验证未开启")
}

func (m *Module) setupTOTP(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Password string `json:"password"`
	}
	if err := readAuthJSON(r, &body); err != nil {
		return err
	}
	attempt, err := m.reserveAttempt(w, r, "")
	if err != nil {
		return err
	}
	defer attempt.release(r.Context())
	a, err := m.confirmPassword(w, r, attempt, body.Password, "password", "auth.totp_setup")
	if err != nil {
		return err
	}
	if a.totp {
		return totpConflict(true)
	}
	key := make([]byte, 20)
	rand.Read(key)
	defer clear(key)
	ctx := r.Context()
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		current, err := confirmedAdmin(ctx, tx, a)
		if err != nil {
			return err
		}
		if current.totp {
			return totpConflict(true)
		}
		now := time.Now()
		if _, err := tx.ExecContext(ctx, `UPDATE admin SET totp_pending_enc = ?, totp_pending_session_id = ?,
			totp_pending_until = ?, updated_at = ? WHERE id = 1`, m.Secrets.Seal(pendingAAD, key),
			httpapi.PrincipalFrom(ctx).SessionID, store.Millis(now.Add(pendingLifetime)), store.Millis(now)); err != nil {
			return err
		}
		return m.Record(ctx, tx, AuditEntry{Actor: "admin", Action: "auth.totp_setup", TargetType: "admin"})
	})
	if err != nil {
		return err
	}
	value := totpEncoding.EncodeToString(key)
	query := url.Values{"secret": {value}, "issuer": {totpIssuedFor}, "algorithm": {"SHA1"}, "digits": {"6"}, "period": {"30"}}
	label := strings.ReplaceAll(a.username, ":", "：")
	u := url.URL{Scheme: "otpauth", Host: "totp", Path: "/" + totpIssuedFor + ":" + label, RawPath: "/" + totpIssuedFor + ":" + url.PathEscape(label), RawQuery: query.Encode()}
	return httpapi.WriteJSON(w, http.StatusOK, map[string]string{"secret": value, "otpauth_url": u.String()})
}

func (m *Module) enableTOTP(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Code string `json:"code"`
	}
	if err := readAuthJSON(r, &body); err != nil {
		return err
	}
	attempt, err := m.reserveAttempt(w, r, "")
	if err != nil {
		return err
	}
	ctx := r.Context()
	defer attempt.release(ctx)
	var factorInvalid bool
	codes := make([]string, recoveryCount)
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if err := sessionActive(ctx, tx); err != nil {
			return err
		}
		var active bool
		var enc []byte
		var owner sql.NullString
		var deadline sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT totp_enabled, totp_pending_enc, totp_pending_session_id, totp_pending_until FROM admin WHERE id = 1`).Scan(&active, &enc, &owner, &deadline); err != nil {
			return err
		}
		if active {
			return totpConflict(true)
		}
		now := time.Now()
		sid := httpapi.PrincipalFrom(ctx).SessionID
		if len(enc) == 0 || !owner.Valid || owner.String != sid || !deadline.Valid || deadline.Int64 <= store.Millis(now) {
			return apierr.Conflict("totp_setup_required", "请在当前会话重新设置两步验证")
		}
		key, err := m.Secrets.Open(pendingAAD, enc)
		if err != nil {
			return err
		}
		defer clear(key)
		step, ok := matchTOTP(key, body.Code, m.factorTime(), 0)
		if !ok {
			factorInvalid = true
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE admin SET totp_secret_enc = ?, totp_enabled = 1, totp_last_step = ?,
			totp_pending_enc = NULL, totp_pending_session_id = NULL, totp_pending_until = NULL, updated_at = ? WHERE id = 1`,
			m.Secrets.Seal(totpAAD, key), step, store.Millis(now)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM admin_recovery_codes`); err != nil {
			return err
		}
		for i := range codes {
			codes[i] = randomToken(16)
			hash := sha256.Sum256([]byte(codes[i]))
			if _, err := tx.ExecContext(ctx, `INSERT INTO admin_recovery_codes (code_hash) VALUES (?)`, hash[:]); err != nil {
				return err
			}
		}
		if err := revokeOtherRows(ctx, tx); err != nil {
			return err
		}
		return m.Record(ctx, tx, AuditEntry{Actor: "admin", Action: "auth.totp_enable", TargetType: "admin"})
	})
	if err != nil {
		return err
	}
	if factorInvalid {
		return m.auditedRejection(ctx, attempt, "auth.totp_enable", credentialField("code", "invalid_totp", "验证码无效"))
	}
	return httpapi.WriteJSON(w, http.StatusOK, map[string][]string{"codes": codes})
}

func (m *Module) disableTOTP(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Password string `json:"password"`
		Code     string `json:"code"`
	}
	if err := readAuthJSON(r, &body); err != nil {
		return err
	}
	attempt, err := m.reserveWithFactor(w, r, "", body.Code)
	if err != nil {
		return err
	}
	defer attempt.release(r.Context())
	a, err := m.confirmPassword(w, r, attempt, body.Password, "password", "auth.totp_disable")
	if err != nil {
		return err
	}
	ctx := r.Context()
	var factorInvalid bool
	var wait time.Duration
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		current, err := confirmedAdmin(ctx, tx, a)
		if err != nil {
			return err
		}
		if !current.totp {
			return totpConflict(false)
		}
		factor, delay, err := m.verifyFactor(ctx, tx, body.Code)
		wait = delay
		if err != nil || wait > 0 {
			return err
		}
		if factor == "" {
			factorInvalid = true
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE admin SET totp_enabled = 0, totp_last_step = 0, totp_secret_enc = NULL,
			totp_pending_enc = NULL, totp_pending_session_id = NULL, totp_pending_until = NULL, updated_at = ? WHERE id = 1`, store.Millis(time.Now())); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM admin_recovery_codes`); err != nil {
			return err
		}
		if err := revokeOtherRows(ctx, tx); err != nil {
			return err
		}
		return m.Record(ctx, tx, AuditEntry{Actor: "admin", Action: "auth.totp_disable", TargetType: "admin"})
	})
	if err != nil {
		return err
	}
	if wait > 0 {
		return m.chargeFactorWait(w, r, attempt, wait)
	}
	if factorInvalid {
		return m.auditedRejection(ctx, attempt, "auth.totp_disable", credentialField("code", "invalid_totp", "验证码或恢复码无效"))
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (m *Module) confirmPassword(w http.ResponseWriter, r *http.Request, attempt *attemptReservation, password, field, action string) (administrator, error) {
	ctx := r.Context()
	a, err := readAdmin(ctx, m.DB)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return a, err
	}
	if err := m.acquireForRequest(w, r); err != nil {
		return a, err
	}
	ok := m.passwordCheck(a.hash, password)
	m.releasePassword()
	if ok != 1 {
		return a, m.auditedRejection(ctx, attempt, action, credentialField(field, "invalid_credentials", "当前密码错误"))
	}
	if err := ctx.Err(); err != nil {
		return a, m.auditedRejection(ctx, attempt, action, err)
	}
	return a, nil
}

func confirmedAdmin(ctx context.Context, tx *sql.Tx, before administrator) (administrator, error) {
	if err := sessionActive(ctx, tx); err != nil {
		return administrator{}, err
	}
	a, err := readAdmin(ctx, tx)
	if errors.Is(err, sql.ErrNoRows) || err == nil && a != before {
		return a, apierr.Unauthorized()
	}
	return a, err
}

func revokeOtherRows(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id <> ?`, httpapi.PrincipalFrom(ctx).SessionID)
	return err
}
