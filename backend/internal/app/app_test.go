package app

import (
	"context"
	"log/slog"
	"testing"

	"github.com/dingding229/ZFrp/backend/internal/config"
)

// 启动、停止、再次启动都应成功，密钥与数据库可重复使用。
func TestRunTwice(t *testing.T) {
	cfg := config.Server{Listen: "127.0.0.1:0", DataDir: t.TempDir()}
	for range 2 {
		ctx, cancel := context.WithCancel(t.Context())
		started := make(chan struct{})
		log := slog.New(notify{slog.DiscardHandler, started})
		done := make(chan error, 1)
		go func() { done <- Run(ctx, cfg, log) }()
		select {
		case <-started:
		case err := <-done:
			t.Fatalf("启动失败: %v", err)
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

type notify struct {
	slog.Handler
	ch chan struct{}
}

func (n notify) Enabled(context.Context, slog.Level) bool { return true }
func (n notify) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "面板已启动" {
		close(n.ch)
	}
	return nil
}
func (n notify) WithAttrs([]slog.Attr) slog.Handler { return n }
func (n notify) WithGroup(string) slog.Handler      { return n }
