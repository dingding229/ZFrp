package stats_test

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/dingding229/ZFrp/backend/internal/app"
	"github.com/dingding229/ZFrp/backend/internal/config"
)

type startupLog struct {
	slog.Handler
	started          chan struct{}
	statsUnavailable *atomic.Bool
}

func (l startupLog) Enabled(context.Context, slog.Level) bool { return true }
func (l startupLog) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l startupLog) WithGroup(string) slog.Handler            { return l }
func (l startupLog) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "流量统计未接线" && r.Level == slog.LevelError {
		l.statsUnavailable.Store(true)
	}
	if r.Message == "面板已启动" {
		close(l.started)
	}
	return nil
}

func TestAppStartsWhenStatsNotWired(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{})
	done := make(chan error, 1)
	var noted atomic.Bool
	logger := slog.New(startupLog{slog.DiscardHandler, started, &noted})
	cfg := config.Server{Listen: "127.0.0.1:0", DataDir: t.TempDir()}
	go func() { done <- app.Run(ctx, cfg, logger) }()
	select {
	case err := <-done:
		t.Fatalf("app failed to start without stats wiring: %v", err)
	case <-started:
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// Until the O1/O2/app production adapters are injected, app must log the
	// incomplete setup. Replace this with a positive integration test at wiring.
	if !noted.Load() {
		t.Fatal("app did not diagnose its missing stats adapter")
	}
}
