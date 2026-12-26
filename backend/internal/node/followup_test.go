package node_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/node"
)

func receiveFollowup[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for callback")
		var zero T
		return zero
	}
}

func TestOptionalTimeoutGetsFreshCallbackBudgetAndStableConnection(t *testing.T) {
	t.Parallel()
	type observation struct {
		ctx        context.Context
		done       <-chan struct{}
		connection node.Connection
		ok         bool
	}
	observe := func(ctx context.Context) observation {
		c, ok := node.ConnectionFromContext(ctx)
		return observation{ctx, ctx.Done(), c, ok}
	}
	first, second, sample := make(chan observation, 2), make(chan observation, 2), make(chan observation, 2)
	const budget = 120 * time.Millisecond
	p := newPanel(t, func(m *node.Module) {
		m.SetHandlerTimeout(budget)
		m.OnConnect(node.Optional(func(ctx context.Context, _ string, _ protocol.Hello) error {
			<-ctx.Done()
			first <- observe(ctx)
			return nil // timeout must count even if a cooperative handler returned nil
		}))
		m.OnConnect(func(ctx context.Context, _ string, _ protocol.Hello) error {
			second <- observe(ctx)
			return ctx.Err()
		})
		m.Handle(protocol.TypeStatsBatch, func(ctx context.Context, _ string, _ protocol.Envelope) error {
			sample <- observe(ctx)
			return ctx.Err()
		})
	})
	if _, ok := node.ConnectionFromContext(t.Context()); ok {
		t.Fatal("non-callback context has a connection")
	}
	cred := newNode(t, p, "s")
	a := connect(t, p, cred)
	x, y := receiveFollowup(t, first), receiveFollowup(t, second)
	firstDeadline, _ := x.ctx.Deadline()
	secondDeadline, _ := y.ctx.Deadline()
	if !secondDeadline.After(firstDeadline.Add(budget/2)) || x.ctx.Err() != context.DeadlineExceeded {
		t.Fatalf("callback budgets: %s, %s, %v", firstDeadline, secondDeadline, x.ctx.Err())
	}
	a.send(protocol.TypeStatsBatch, "", protocol.StatsBatch{})
	z := receiveFollowup(t, sample)
	if e := a.recv(); e.Type != protocol.TypeAck {
		t.Fatalf("sample not acknowledged: %+v", e)
	}
	if !x.ok || !y.ok || !z.ok || x.connection != y.connection || y.connection != z.connection || x.done == y.done || y.done == z.done {
		t.Fatal("separate callback lifetimes must share a connection identity")
	}
	select {
	case <-x.connection.Done():
		t.Fatal("connection expired with callback")
	default:
	}
	a.ws.CloseNow()
	receiveFollowup(t, x.connection.Done())
	connect(t, p, cred)
	newer := receiveFollowup(t, second)
	if newer.connection == x.connection {
		t.Fatal("new hello reused old connection identity")
	}
}

func TestOfflineViewsAgreeWhileHandlerExits(t *testing.T) {
	t.Parallel()
	entered, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	p := newPanel(t, func(m *node.Module) {
		m.OnConnect(func(ctx context.Context, _ string, _ protocol.Hello) error {
			close(entered)
			<-ctx.Done()
			close(canceled)
			<-release
			return ctx.Err()
		})
	})
	defer unblock()
	cred := newNode(t, p, "s")
	a := connect(t, p, cred)
	receiveFollowup(t, entered)
	a.ws.CloseNow()
	receiveFollowup(t, canceled)
	assertOnline := func(path string, wantCount int) {
		t.Helper()
		var page struct{ Items []struct{ Online bool } }
		if status := p.Do("GET", path, nil, &page); status != http.StatusOK || len(page.Items) != wantCount || (wantCount == 1 && page.Items[0].Online) {
			t.Fatalf("%s: %d %+v", path, status, page)
		}
	}
	var detail struct{ Online bool }
	if p.Do("GET", "/nodes/"+cred.nodeID, nil, &detail) != 200 || detail.Online || p.Node.Online(cred.nodeID) {
		t.Fatal("canceled connection still online")
	}
	assertOnline("/nodes?online=true", 0)
	assertOnline("/nodes?online=false", 1)
}

func TestInvalidEnrollmentDoesNotWaitForWriter(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	expired, used := p.Code("expired", ""), p.Code("used", "")
	if _, err := p.DB.Exec(`UPDATE enrollments SET expires_at = 0 WHERE node_name = 'expired'`); err != nil {
		t.Fatal(err)
	}
	if status, _ := enroll(t, p, used, hashOf(t, protocol.NewSecret())); status != http.StatusOK {
		t.Fatal(status)
	}
	tx, err := p.DB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	client := &http.Client{Timeout: time.Second}
	hash := hashOf(t, protocol.NewSecret())
	var expected string
	for _, code := range []string{"not-issued", expired, used} {
		body := strings.NewReader(`{"code":"` + code + `","secret_sha256":"` + hash + `"}`)
		resp, err := client.Post(p.URL+protocol.EnrollPath, "application/json", body)
		if err != nil {
			t.Fatal("invalid enrollment waited on writer:", err)
		}
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusUnauthorized || !strings.Contains(string(raw), `"invalid_enrollment"`) {
			t.Fatalf("%d %s: %v", resp.StatusCode, raw, err)
		}
		var envelope struct {
			Error map[string]json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(raw, &envelope); err != nil {
			t.Fatal(err)
		}
		delete(envelope.Error, "request_id")
		comparable, err := json.Marshal(envelope.Error)
		if err != nil {
			t.Fatal(err)
		}
		if expected != "" && string(comparable) != expected {
			t.Fatalf("invalid responses differ: %s / %s", expected, comparable)
		}
		expected = string(comparable)
	}
}

func TestOfflineWriteFailureStillPublishes(t *testing.T) {
	t.Parallel()
	logs := make(chan string, 128)
	p := newPanel(t, func(m *node.Module) { m.Log = followupLogger(logs) })
	cred := newNode(t, p, "s")
	a := connect(t, p, cred)
	eventually(t, "online record", func() bool { return countEvents(p, cred.nodeID, "node.online") == 1 })
	if _, err := p.DB.Exec(`CREATE TRIGGER fail_offline BEFORE INSERT ON node_events WHEN NEW.type = 'node.offline' BEGIN SELECT RAISE(ABORT, 'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	sub := p.Bus.Subscribe(16)
	defer sub.Close()
	a.ws.CloseNow()
	for {
		e := receiveFollowup(t, sub.C)
		if e.Topic == events.NodeChanged && e.EntityID == cred.nodeID && e.Data.(map[string]any)["online"] == false {
			break
		}
	}
	for {
		line := receiveFollowup(t, logs)
		if strings.Contains(line, "level=ERROR") && strings.Contains(line, "记录离线事件失败") {
			return
		}
	}
}

func TestNormalDisconnectDuringRegistrationIsNotAnError(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	logs := make(chan string, 128)
	p := newPanel(t, func(m *node.Module) {
		m.Log = followupLogger(logs)
		m.BeforeRegister(func() { close(entered); <-release })
	})
	defer unblock()
	cred := newNode(t, p, "s")
	a := open(t, p, cred)
	a.send(protocol.TypeHello, "", hello())
	if e := a.recv(); e.Type != protocol.TypeWelcome {
		t.Fatalf("expected welcome: %+v", e)
	}
	receiveFollowup(t, entered)
	if err := a.ws.Close(websocket.StatusNormalClosure, "done"); err != nil {
		t.Fatal(err)
	}
	unblock()
	for {
		line := receiveFollowup(t, logs)
		if strings.Contains(line, "核对凭证失败") || strings.Contains(line, "节点已连接") {
			t.Fatal(line)
		}
		if strings.Contains(line, "登记前连接已结束") {
			return
		}
	}
}

type followupLogWriter chan string

func (w followupLogWriter) Write(p []byte) (int, error) {
	select {
	case w <- string(p):
	default:
	}
	return len(p), nil
}

func followupLogger(lines chan string) *slog.Logger {
	return slog.New(slog.NewTextHandler(followupLogWriter(lines), &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func TestOfflineWriteWaitsBeyondWireCloseGrace(t *testing.T) {
	t.Parallel()
	done := make(chan node.Connection, 1)
	p := newPanel(t, func(m *node.Module) {
		m.OnConnect(func(ctx context.Context, _ string, _ protocol.Hello) error {
			c, _ := node.ConnectionFromContext(ctx)
			done <- c
			return nil
		})
	})
	cred := newNode(t, p, "waiting")
	a := connect(t, p, cred)
	connection := receiveFollowup(t, done)
	tx, err := p.DB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	a.ws.CloseNow()
	receiveFollowup(t, connection.Done())
	// FastTimers sets the wire close grace to 500 ms; it must not govern offline writes.
	time.Sleep(800 * time.Millisecond)
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "offline event persisted after writer lock released", func() bool {
		return countEvents(p, cred.nodeID, "node.offline") == 1
	})
}
