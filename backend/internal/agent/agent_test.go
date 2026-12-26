package agent

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/dingding229/ZFrp/backend/internal/agent/link"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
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
		for _, path := range []string{".quarantine-ins_1", ".create-ins_1", ".trash-ins_1"} {
			if err := os.MkdirAll(dir.Path("instances", path), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if hasInstances(dir) {
			t.Fatal("隐藏目录不代表有可运行的实例")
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

func TestFrpComponentQueuesSupervisorEventsAndCoalescesChanges(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	dir, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	components, err := newComponents(dir, log)
	if err != nil {
		t.Fatal(err)
	}
	var component *frpComponent
	for _, c := range components {
		if f, ok := c.(*frpComponent); ok {
			component = f
		}
	}
	if component == nil {
		t.Fatal("没有注册 frp 组件")
	}
	u := &url.URL{Scheme: "http", Host: "127.0.0.1:1"}
	l, err := link.New(link.Options{Log: log, Dir: dir, PanelURL: u})
	if err != nil {
		t.Fatal(err)
	}
	component.Register(l)
	component.supervisor.Changed()
	component.supervisor.Changed()
	if n := len(component.changed); n != 1 {
		t.Fatalf("两次状态变化应只缓冲一个信号，实际 %d", n)
	}
	component.supervisor.Emit(protocol.Event{Type: "config.restored", Message: "恢复事件", Level: protocol.LevelInfo})
	entries, err := os.ReadDir(dir.Path("outbox"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("离线事件未进入发送队列: %v, %v", entries, err)
	}
	raw, err := os.ReadFile(dir.Path("outbox", entries[0].Name()))
	if err != nil || !bytes.Contains(raw, []byte("config.restored")) {
		t.Fatalf("发送队列事件不对: %s, %v", raw, err)
	}
}

// 真正的 link 在收到 welcome 前不能 Send。期间仅通知一次，验证不会等到每分钟的全量上报。
func TestFrpStatusRetriesDuringWelcome(t *testing.T) {
	t.Run("补发", func(t *testing.T) { testFrpStatusDuringWelcome(t, true) })
	t.Run("停止", func(t *testing.T) { testFrpStatusDuringWelcome(t, false) })
}

func testFrpStatusDuringWelcome(t *testing.T, sendWelcome bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	hello, allowWelcome, received := make(chan struct{}), make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		var e protocol.Envelope
		if err := wsjson.Read(ctx, conn, &e); err != nil || e.Type != protocol.TypeHello {
			t.Errorf("没有收到 hello: %v (%s)", err, e.Type)
			return
		}
		close(hello)
		select {
		case <-ctx.Done():
			return
		case <-allowWelcome:
		}
		welcome, _ := protocol.NewEnvelope("msg_welcome", protocol.TypeWelcome, "", protocol.Welcome{Protocol: protocol.MinVersion, NodeID: "nod_test", HeartbeatSeconds: 60})
		if err := wsjson.Write(ctx, conn, welcome); err != nil {
			t.Error(err)
			return
		}
		if err := wsjson.Read(ctx, conn, &e); err != nil || e.Type != protocol.TypeInstanceStatus {
			t.Errorf("welcome 后未及时补发状态: %v (%s)", err, e.Type)
			return
		}
		close(received)
	}))
	defer server.Close()
	dir, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := state.WriteJSON(dir.Path("identity.json"), map[string]string{"node_id": "nod_test", "secret": "test-credential"}); err != nil {
		t.Fatal(err)
	}
	panelURL, _ := url.Parse(server.URL)
	log := slog.New(slog.DiscardHandler)
	l, err := link.New(link.Options{Log: log, Dir: dir, PanelURL: panelURL})
	if err != nil {
		t.Fatal(err)
	}
	components, err := newComponents(dir, log)
	if err != nil {
		t.Fatal(err)
	}
	c := components[0].(*frpComponent)
	for _, component := range components {
		component.Register(l)
	}
	done := make(chan error, 1)
	go func() { done <- run(ctx, log, l, components, false) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("待重试的状态阻碍停机")
		}
	}()
	select {
	case <-hello:
	case <-ctx.Done():
		t.Fatal("未收到 hello")
	}
	c.supervisor.Changed()
	// 给上报协程时间取出这个唯一信号并在离线状态下尝试发送。
	select {
	case <-time.After(3 * reportRetry):
	case <-ctx.Done():
		t.Fatal("等待延迟 welcome 超时")
	}
	if !sendWelcome {
		return // cleanup 取消 ctx，此时仍在等待或重试，必须立即退出。
	}
	close(allowWelcome)
	select {
	case <-received:
	case <-ctx.Done():
		t.Fatal("welcome 后丢失了握手期间的状态变化")
	}
}

func TestReportChangesBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		c := &frpComponent{changed: make(chan struct{}, 1)}
		done := make(chan struct{})
		var calls int
		var received []int
		online, revision := false, 1
		go func() {
			defer close(done)
			c.reportChanges(ctx, func() error {
				calls++
				if !online {
					return link.ErrOffline
				}
				received = append(received, revision)
				return nil
			})
		}()
		retryAfter := func(delay time.Duration) {
			t.Helper()
			before := calls
			time.Sleep(delay - time.Nanosecond)
			synctest.Wait()
			if calls != before {
				t.Fatalf("未到 %v 就重试: %d -> %d", delay, before, calls)
			}
			time.Sleep(time.Nanosecond)
			synctest.Wait()
			if calls != before+1 {
				t.Fatalf("应恰好在 %v 重试一次: %d -> %d", delay, before, calls)
			}
		}
		c.changed <- struct{}{}
		synctest.Wait()
		if calls != 1 {
			t.Fatalf("首次变化应立即发送: %d", calls)
		}
		for _, delay := range []time.Duration{200, 400, 800, 1600, 3200, 5000, 5000} {
			retryAfter(delay * time.Millisecond)
		}

		// 在 5 秒退避期间收到新变化，缩短为 200ms；相邻变化不能把它再往后推。
		time.Sleep(time.Second)
		revision = 2
		c.changed <- struct{}{}
		synctest.Wait()
		time.Sleep(100 * time.Millisecond)
		revision = 3
		c.changed <- struct{}{}
		synctest.Wait()
		retryAfter(100 * time.Millisecond)
		online = true
		retryAfter(400 * time.Millisecond)
		if len(received) != 1 || received[0] != 3 {
			t.Fatalf("连接恢复后只发送合并的最新状态: %v", received)
		}
		before := calls
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if calls != before {
			t.Fatal("发送成功后不应继续重试")
		}
		online = false
		c.changed <- struct{}{}
		synctest.Wait()
		if calls != before+1 {
			t.Fatal("成功后的新变化应立即尝试发送")
		}
		retryAfter(200 * time.Millisecond)
		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("等待重试时取消应立即退出")
		}
	})
}
