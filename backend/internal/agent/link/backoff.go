package link

import (
	"context"
	"math/rand/v2"
	"time"
)

type backoff struct{ cur time.Duration }

// next 返回下次等待时间：每次翻倍，再乘以 0.5–1.5 的随机系数，避免面板重启后所有节点同时重连。
func (b *backoff) next(t timing) time.Duration {
	b.cur = min(max(b.cur*2, t.backoffMin), t.backoffMax)
	return time.Duration(float64(b.cur) * (0.5 + rand.Float64()))
}

// A recently switched panel may already have an administrator but not the
// restored credentials. Spend one bounded retry budget across transient errors;
// only a successful session replenishes it.
type retryRejected struct {
	used int
	wait backoff
}

func (r *retryRejected) next(t timing) time.Duration {
	const shortRetries = 8
	if r.used >= shortRetries {
		return t.rejected
	}
	r.used++
	return r.wait.next(t)
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
