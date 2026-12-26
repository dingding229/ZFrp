// Package collector samples the local frps dashboard and persists batches before
// the agent's WebSocket transport offers them to the panel.
package collector

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

const DefaultInterval = 30 * time.Second

// Empty in production. The remote test runner sets it only when linking the
// dedicated E2E executable; this is not a runtime setting.
var e2eSampleInterval string

func configuredInterval(value string) time.Duration {
	if v, err := time.ParseDuration(value); err == nil && v > 0 {
		return v
	}
	return DefaultInterval
}

// Target is an endpoint for one running frps process. Epoch must uniquely
// identify the process lifetime (not the configuration revision or wall time).
// Location must be the timezone inherited by that process; nil means time.Local.
type Target struct {
	InstanceID, Epoch       string
	Address, User, Password string
	Location                *time.Location
}

// Source is the adapter boundary for the O2 supervisor. The second listing
// after sampling must reflect any intervening restart/endpoint change.
type Source interface {
	FrpsTargets(context.Context) ([]Target, error)
}

type Collector struct {
	Source   Source
	Queue    *Queue
	Log      *slog.Logger
	Interval time.Duration
	// EmitWarning must persist the event to link outbox before returning nil.
	EmitWarning func(protocol.Event) error
	lastNotice  time.Time
}

func (c *Collector) Run(ctx context.Context) error {
	interval := c.Interval
	if interval <= 0 {
		interval = configuredInterval(e2eSampleInterval)
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var lastWarn time.Time
	for {
		if err := c.Poll(ctx); err != nil && ctx.Err() == nil && c.Log != nil && time.Since(lastWarn) >= time.Minute {
			lastWarn = time.Now()
			c.Log.Warn("采集 frps 流量失败", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Poll uses a complete snapshot or no snapshot. An unavailable endpoint must
// not produce a zero sample or an artificial disappearance.
func (c *Collector) Poll(ctx context.Context) (err error) {
	defer func() {
		if ctx.Err() == nil {
			err = errors.Join(err, c.emitDrops())
		}
	}()
	targets, err := c.Source.FrpsTargets(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, target := range targets {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		b, err := c.sample(ctx, target)
		if err == nil {
			var current []Target
			current, err = c.Source.FrpsTargets(ctx)
			if err == nil && !slices.Contains(current, target) {
				err = errors.New("采样时 frps 进程已变更")
			}
			if err == nil {
				err = c.Queue.Record(b)
			}
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (c *Collector) sample(ctx context.Context, t Target) (protocol.StatsBatch, error) {
	loc := t.Location
	if loc == nil {
		loc = time.Local
	}
	before := time.Now().In(loc)
	day := before.Format(time.DateOnly)
	samples, err := readProxies(ctx, t)
	if err != nil {
		return protocol.StatsBatch{}, err
	}
	after := time.Now().In(loc)
	if after.Format(time.DateOnly) != day {
		return protocol.StatsBatch{}, errors.New("采样跨过 frps 日期边界")
	}
	// frp's DateCounter ignores backwards local dates. Keep the latest
	// observed date for this epoch across agent restarts (Queue.Record).
	slices.SortFunc(samples, func(a, b protocol.ProxySample) int { return strings.Compare(a.Name, b.Name) })
	return protocol.StatsBatch{InstanceID: t.InstanceID, Epoch: t.Epoch, ServerDay: day, SampledAt: after.UTC(), Proxies: samples}, nil
}

func (c *Collector) emitDrops() error {
	now := time.Now()
	if !c.lastNotice.IsZero() && now.Sub(c.lastNotice) < 5*time.Minute {
		return nil
	}
	total, n := c.Queue.dropNotice()
	if n == 0 {
		return nil
	}
	c.lastNotice = now
	if c.EmitWarning == nil {
		if c.Log != nil {
			c.Log.Warn("流量离线缓冲区已满，已丢弃部分未发送样本", "dropped", n)
		}
		// No confirmed event writer: don't mark the notice as delivered.
		return nil
	}
	if err := c.EmitWarning(protocol.Event{Level: protocol.LevelWarning, Type: "stats.buffer_dropped", Message: "流量离线缓冲区已满，已丢弃部分未发送样本", Detail: map[string]string{"dropped": strconv.FormatUint(n, 10)}, OccurredAt: now.UTC()}); err != nil {
		return err
	}
	return c.Queue.markDropNotice(total)
}
