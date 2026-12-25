package agent

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"testing"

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
	if err := run(t.Context(), l, []Component{&fakeComponent{err: boom}, other}); !errors.Is(err, boom) || !other.stopped {
		t.Fatalf("err=%v stopped=%v", err, other.stopped)
	}
}
