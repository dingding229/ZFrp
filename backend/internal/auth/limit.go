package auth

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const maxFailures = 5
const failureWindow = 10 * time.Minute
const attemptRetention = 24 * time.Hour
const pendingAttemptTTL = 30 * time.Second

func sourceKey(raw string) string {
	ip, err := netip.ParseAddr(raw)
	if err != nil {
		return raw
	}
	ip = ip.WithZone("").Unmap()
	if ip.Is6() {
		return netip.PrefixFrom(ip, 64).Masked().String()
	}
	return ip.String()
}

type attemptReservation struct {
	m             *Module
	id            int64
	kept, settled bool
}

func (a *attemptReservation) retain(ctx context.Context, q store.Querier) error {
	a.kept = true
	_, err := q.ExecContext(ctx, `UPDATE login_attempts SET reserved_until=NULL WHERE id=?`, a.id)
	return err
}

func (a *attemptReservation) release(ctx context.Context) {
	if a.settled {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	q := `DELETE FROM login_attempts WHERE id = ? AND reserved_until IS NOT NULL`
	if a.kept {
		q = `UPDATE login_attempts SET reserved_until = NULL WHERE id = ?`
	}
	// 未通过真实校验只撤销占位；异常中断留下的占位也会短期自动失效。
	_, _ = a.m.DB.ExecContext(ctx, q, a.id)
}

// 不读取转发头；未登录使用入口核验过的源地址，二次确认使用独立的会话桶。
func (m *Module) reserveAttempt(w http.ResponseWriter, r *http.Request, scope string) (*attemptReservation, error) {
	return m.reserveWithFactor(w, r, scope, "")
}

func (m *Module) reserveWithFactor(w http.ResponseWriter, r *http.Request, scope, code string) (*attemptReservation, error) {
	ctx := r.Context()
	ip := sourceKey(httpapi.ClientIP(ctx))
	key := ip
	if sid := httpapi.PrincipalFrom(ctx).SessionID; sid != "" {
		key = "session:" + sid
	} else if scope != "" {
		key = scope + ":" + ip
	}
	var factorBlocked bool
	blocked := func(q store.Querier, now time.Time) (time.Duration, error) {
		if shortFactor(code) {
			wait, err := attemptBlock(ctx, q, factorWaitKey(ctx), now)
			if err != nil || wait > 0 {
				factorBlocked = wait > 0
				return wait, err
			}
		}
		return attemptBlock(ctx, q, key, now)
	}
	deny := func(wait time.Duration) error {
		if factorBlocked {
			return m.rateLimitReply(w, ip, wait, factorWaitMessage)
		}
		return m.denyAttempt(w, ip, wait)
	}
	window, err := blocked(m.DB, time.Now())
	if err != nil {
		return nil, err
	}
	if window > 0 {
		return nil, deny(window)
	}
	a := &attemptReservation{m: m}
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		now := time.Now()
		window, err = blocked(tx, now)
		if err != nil || window > 0 {
			return err
		}
		return tx.QueryRowContext(ctx, `INSERT INTO login_attempts(ip,success,created_at,reserved_until) VALUES (?,0,?,?) RETURNING id`,
			key, store.Millis(now), store.Millis(now.Add(pendingAttemptTTL))).Scan(&a.id)
	})
	if err == nil && window > 0 {
		return nil, deny(window)
	}
	return a, err
}

func attemptBlock(ctx context.Context, q store.Querier, key string, now time.Time) (time.Duration, error) {
	var count int
	var until int64
	cutoff, ms := store.Millis(now.Add(-failureWindow)), store.Millis(now)
	err := q.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MIN(until),0) FROM (
  SELECT COALESCE(reserved_until, created_at + ?) AS until FROM login_attempts
  WHERE ip=? AND created_at>? AND created_at<=? AND success=0 AND (reserved_until IS NULL OR reserved_until>?)
  ORDER BY until DESC LIMIT ?)`, failureWindow.Milliseconds(), key, cutoff, ms, ms, maxFailures).Scan(&count, &until)
	if err != nil || count < maxFailures {
		return 0, err
	}
	return time.Duration(until-ms) * time.Millisecond, nil
}

func (m *Module) denyAttempt(w http.ResponseWriter, ip string, wait time.Duration) error {
	return m.rateLimitReply(w, ip, wait, "尝试过多，请稍后再试")
}

func (m *Module) rateLimitReply(w http.ResponseWriter, ip string, wait time.Duration, message string) error {
	m.throttle.note(ip, true)
	w.Header().Set("Retry-After", strconv.FormatInt(int64((wait+time.Second-1)/time.Second), 10))
	return apierr.New(http.StatusTooManyRequests, "rate_limited", message)
}

const factorWaitMessage = "两步验证码尝试过多，请稍后重试，或使用一次性恢复码"

func shortFactor(code string) bool {
	if len(code) != 6 {
		return false
	}
	for i := range len(code) {
		if code[i] < '0' || code[i] > '9' {
			return false
		}
	}
	return true
}

func factorWaitKey(ctx context.Context) string {
	if sid := httpapi.PrincipalFrom(ctx).SessionID; sid != "" {
		return "factor_wait:session:" + sid
	}
	return "factor_wait:" + sourceKey(httpapi.ClientIP(ctx))
}

func (m *Module) chargeFactorWait(w http.ResponseWriter, r *http.Request, a *attemptReservation, wait time.Duration) error {
	a.kept = true
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
	defer cancel()
	if _, err := m.DB.ExecContext(ctx, `UPDATE login_attempts SET ip=?,reserved_until=NULL WHERE id=?`, factorWaitKey(ctx), a.id); err != nil {
		return err
	}
	a.settled = true
	return m.rateLimitReply(w, sourceKey(httpapi.ClientIP(ctx)), wait, factorWaitMessage)
}

const factorBurst = 8
const factorIdleReset = 30 * time.Minute
const maxFactorDelay = 15 * time.Minute

type factorBackoff struct {
	failures    int
	retry, last int64
}

func readFactorBackoff(ctx context.Context, q store.Querier, now time.Time) (factorBackoff, error) {
	var b factorBackoff
	err := q.QueryRowContext(ctx, `SELECT failures,retry_at,last_failure_at FROM auth_totp_backoff WHERE id=1`).Scan(&b.failures, &b.retry, &b.last)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && store.Millis(now.Add(-factorIdleReset)) >= b.last) {
		return factorBackoff{}, nil
	}
	if err == nil && b.last > store.Millis(now) {
		delay := min(maxFactorDelay, max(0, time.Duration(b.retry-b.last)*time.Millisecond))
		b.last, b.retry = store.Millis(now), store.Millis(now.Add(delay))
		_, err = q.ExecContext(ctx, `UPDATE auth_totp_backoff SET last_failure_at=?, retry_at=? WHERE id=1`, b.last, b.retry)
	}
	return b, err
}

func (b factorBackoff) delay(now time.Time) time.Duration {
	// Clamp persisted wall-clock deadlines after a backwards clock adjustment.
	return min(maxFactorDelay, max(0, time.Duration(b.retry-store.Millis(now))*time.Millisecond))
}

func (b factorBackoff) fail(ctx context.Context, q store.Querier, now time.Time) error {
	n := min(b.failures+1, factorBurst+5)
	delay := time.Duration(0)
	if n >= factorBurst {
		delay = min(maxFactorDelay, (30*time.Second)<<uint(n-factorBurst))
	}
	_, err := q.ExecContext(ctx, `INSERT INTO auth_totp_backoff(id,failures,retry_at,last_failure_at) VALUES(1,?,?,?)
  ON CONFLICT(id) DO UPDATE SET failures=excluded.failures,retry_at=excluded.retry_at,last_failure_at=excluded.last_failure_at`, n, store.Millis(now.Add(delay)), store.Millis(now))
	return err
}

func resetFactorBackoff(ctx context.Context, q store.Querier) error {
	_, err := q.ExecContext(ctx, `DELETE FROM auth_totp_backoff WHERE id=1`)
	return err
}

func (m *Module) purge(ctx context.Context, now time.Time) error {
	for {
		var n1, n2 int64
		err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
			a, err := tx.ExecContext(ctx, `DELETE FROM login_attempts WHERE id IN (SELECT id FROM login_attempts WHERE created_at<=? ORDER BY created_at LIMIT 1000)`, store.Millis(now.Add(-attemptRetention)))
			if err != nil {
				return err
			}
			n1, err = a.RowsAffected()
			if err != nil {
				return err
			}
			b, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id IN (SELECT id FROM sessions WHERE expires_at<=? ORDER BY expires_at LIMIT 1000)`, store.Millis(now))
			if err != nil {
				return err
			}
			n2, err = b.RowsAffected()
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `UPDATE admin SET totp_pending_enc=NULL,totp_pending_session_id=NULL,totp_pending_until=NULL WHERE totp_pending_until<=?`, store.Millis(now))
			return err
		})
		if err != nil || (n1 < 1000 && n2 < 1000) {
			return err
		}
		// 有积压继续清理；批间让出写锁并允许服务退出。
		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
