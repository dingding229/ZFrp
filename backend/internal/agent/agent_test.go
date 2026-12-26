package agent

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"testing"
	"testing/synctest"

	"github.com/dingding229/ZFrp/backend/internal/agent/link"
	"github.com/dingding229/ZFrp/backend/internal/agent/state"
	"github.com/dingding229/ZFrp/backend/internal/config"
)

type fakeComponent struct {
	err     error
	stopped bool
}

func (*fakeComponent) Register(*link.Link) {}
func (f *fakeComponent) Run(ctx context.Context) error {
	if f.err != nil {
		return f.err
	}
	<-ctx.Done()
	f.stopped = true
	return nil
}

func TestRunNeedsEnrollment(t *testing.T) {
	t.Parallel()
	u, _ := url.Parse("https://panel.invalid")
	err := Run(t.Context(), config.Agent{PanelURL: u, StateDir: t.TempDir()}, slog.New(slog.DiscardHandler))
	if !errors.Is(err, link.ErrNeedsEnrollment) {
		t.Fatal(err)
	}
}

// 一项功能出错时，其余功能都要停止并等待其清理完成，再返回原因。
func TestRunStopsAllComponents(t *testing.T) {
	t.Parallel()
	dir, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse("http://127.0.0.1:1") // 连不上，会一直重试
	l, err := link.New(link.Options{Log: slog.New(slog.DiscardHandler), Dir: dir, PanelURL: u, EnrollCode: "x"})
	if err != nil {
		t.Fatal(err)
	}
	boom, other := errors.New("boom"), &fakeComponent{}
	if err := run(t.Context(), slog.New(slog.DiscardHandler), l, []Component{&fakeComponent{err: boom}, other}, true); !errors.Is(err, boom) || !other.stopped {
		t.Fatalf("err=%v stopped=%v", err, other.stopped)
	}
}

// 身份丢失而无法接入时，已有实例的设备必须让 frp 继续运行；没有实例则退出。
func TestLinkFailureKeepsInstances(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir, err := state.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir.Path("identity.json"), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		if hasInstances(dir) {
			t.Fatal("没有实例目录")
		}
		if err := os.MkdirAll(dir.Path("instances", "ins_1"), 0o700); err != nil {
			t.Fatal(err)
		}
		if !hasInstances(dir) {
			t.Fatal("应识别出实例")
		}
		log := slog.New(slog.DiscardHandler)
		u, _ := url.Parse("https://panel.invalid")
		l, err := link.New(link.Options{Log: log, Dir: dir, PanelURL: u})
		if err != nil {
			t.Fatalf("身份损坏不应阻止启动: %v", err)
		}
		if err := run(t.Context(), log, l, []Component{&fakeComponent{}}, false); !errors.Is(err, link.ErrNeedsEnrollment) {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		c, done := &fakeComponent{}, make(chan error, 1)
		go func() { done <- run(ctx, log, l, []Component{c}, true) }()
		synctest.Wait() // link 已经返回错误
		select {
		case err := <-done:
			t.Fatalf("frp 被停止: %v", err)
		default:
		}
		cancel()
		if err := <-done; err != nil || !c.stopped {
			t.Fatal(err, c.stopped)
		}
	})
}
