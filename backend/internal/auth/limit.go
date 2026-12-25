package auth

import (
	"context"
	"database/sql"
	"net/http"
	"strconv"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const maxFailures = 5
const failureWindow = 10 * time.Minute
const attemptRetention = 24 * time.Hour

// reserveAttempt 在慢哈希/验证码校验前以失败状态占位，避免并发绕过；故障时保守地计入窗口。
// IP 只取入口中间件已核验的地址，不直接读取转发头。
func (m *Module) reserveAttempt(w http.ResponseWriter, r *http.Request) (int64, error) {
	ctx := r.Context()
	ip := httpapi.ClientIP(ctx)
	now := time.Now()
	// 对已达上限的来源，只读检查即拒绝，不争用写锁和慢哈希名额。
	window, err := attemptBlock(ctx, m.DB, ip, now)
	if err != nil {
		return 0, err
	}
	if window > 0 {
		return 0, m.denyAttempt(w, ip, window)
	}
	var attempt int64
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		now = time.Now()
		window, err = attemptBlock(ctx, tx, ip, now)
		if err != nil || window > 0 {
			return err
		}
		return tx.QueryRowContext(ctx, `INSERT INTO login_attempts (ip, success, created_at) VALUES (?, 0, ?) RETURNING id`, ip, store.Millis(now)).Scan(&attempt)
	})
	if err == nil && window > 0 {
		return 0, m.denyAttempt(w, ip, window)
	}
	return attempt, err
}

func attemptBlock(ctx context.Context, q store.Querier, ip string, now time.Time) (time.Duration, error) {
	cutoff := store.Millis(now.Add(-failureWindow))
	var count int
	var oldest int64
	err := q.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MIN(created_at), 0) FROM (
		SELECT created_at FROM login_attempts WHERE ip = ? AND created_at > ? AND created_at <= ? AND success = 0
		ORDER BY created_at DESC LIMIT ?)`, ip, cutoff, store.Millis(now), maxFailures).Scan(&count, &oldest)
	if err != nil || count < maxFailures {
		return 0, err
	}
	return time.Duration(oldest-cutoff) * time.Millisecond, nil
}

func (m *Module) denyAttempt(w http.ResponseWriter, ip string, wait time.Duration) error {
	m.throttle.note(ip, true)
	seconds := int64((wait + time.Second - 1) / time.Second)
	w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
	return apierr.New(http.StatusTooManyRequests, "rate_limited", "尝试过多，请稍后再试")
}

func acceptAttempt(ctx context.Context, q store.Querier, attempt int64) error {
	_, err := q.ExecContext(ctx, `UPDATE login_attempts SET success = 1 WHERE id = ?`, attempt)
	return err
}

func (m *Module) purge(ctx context.Context, now time.Time) error {
	return m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM login_attempts WHERE created_at <= ?`, store.Millis(now.Add(-attemptRetention))); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, store.Millis(now)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE admin SET totp_pending_enc = NULL, totp_pending_session_id = NULL, totp_pending_until = NULL
			WHERE totp_pending_until <= ?`, store.Millis(now))
		return err
	})
}
