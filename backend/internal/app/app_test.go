package app

import (
	"context"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dingding229/ZFrp/backend/internal/config"
)

// 启动、停止、再次启动都应成功，密钥与数据库可重复使用。只有未设置对外地址时才告警。
func TestRunTwice(t *testing.T) {
	cfg := config.Server{Listen: "127.0.0.1:0", DataDir: t.TempDir()}
	for _, public := range []*url.URL{nil, {Scheme: "https", Host: "panel.example.com"}} {
		cfg.PublicURL = public
		ctx, cancel := context.WithCancel(t.Context())
		started := make(chan struct{})
		var warned atomic.Bool
		log := slog.New(notify{slog.DiscardHandler, started, &warned})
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
		if warned.Load() != (public == nil) {
			t.Fatalf("对外地址为 %v 时告警: %v", public, warned.Load())
		}
	}
}

// 数据目录被占用时，第二个面板必须在接触密钥和数据库之前退出。
func TestRunRefusesSharedDataDir(t *testing.T) {
	dir := t.TempDir()
	unlock, err := lockDataDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Server{Listen: "127.0.0.1:0", DataDir: dir}
	if err := Run(t.Context(), cfg, slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("应拒绝启动")
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatalf("不应创建其他文件: %v %v", files, err)
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	again, err := lockDataDir(dir)
	if err != nil {
		t.Fatalf("释放后应能再次加锁: %v", err)
	}
	again()
}

type notify struct {
	slog.Handler
	ch     chan struct{}
	warned *atomic.Bool
}

func (n notify) Enabled(context.Context, slog.Level) bool { return true }
func (n notify) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "面板已启动" {
		close(n.ch)
	}
	if r.Level == slog.LevelWarn && strings.Contains(r.Message, "ZFRP_PUBLIC_URL") {
		n.warned.Store(true)
	}
	return nil
}
func (n notify) WithAttrs([]slog.Attr) slog.Handler { return n }
func (n notify) WithGroup(string) slog.Handler      { return n }
