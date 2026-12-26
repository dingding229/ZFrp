package link

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/agent/state"
)

func testWire(t *testing.T) (*websocket.Conn, *websocket.Conn) {
	t.Helper()
	peer := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		peer <- conn
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	other := linkReceive(t, peer)
	t.Cleanup(func() { conn.CloseNow(); other.CloseNow() })
	return conn, other
}

func newTransientTestSession(t *testing.T) (*session, *websocket.Conn) {
	t.Helper()
	wire, peer := testWire(t)
	dir, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	l := newLink(t, dir, "http://unused", "")
	ctx, cancel := context.WithCancelCause(t.Context())
	s := &session{l: l, conn: wire, ctx: ctx, cancel: cancel, subs: make(chan protocol.Envelope, transientQueue),
		waiting: make(chan struct{}, waitingQueries), queries: make(chan struct{}, maxQueries), replies: make(chan struct{}, maxReplies)}
	t.Cleanup(func() { cancel(nil); wire.CloseNow(); s.wg.Wait() })
	return s, peer
}

func peerFrame(t *testing.T, peer *websocket.Conn) protocol.Envelope {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, raw, err := peer.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	e, err := protocol.ParseEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestTransientResultBeforeChunkAndSharedSubscriptionQueue(t *testing.T) {
	t.Parallel()
	s, peer := newTransientTestSession(t)
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var callbacks atomic.Int32
	var removed atomic.Bool
	sends := make(chan SessionSend, 1)
	cancelResults := make(chan error, 1)
	s.l.HandleTransient(protocol.TypeLogsSubscribe, func(ctx context.Context, _ protocol.Envelope, send SessionSend) (any, func(bool), error) {
		sends <- send
		close(entered)
		<-release
		return "accepted", func(written bool) {
			callbacks.Add(1)
			if !written || ctx.Err() != nil || removed.Load() {
				t.Error("subscribe callback after failed result, cancellation, or unsubscribe")
			}
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			cancelResults <- send(canceled, protocol.Type("logs.chunk"), "must not write")
			if err := send(ctx, protocol.Type("logs.chunk"), "first chunk"); err != nil {
				t.Error(err)
			}
		}, nil
	})
	s.l.Handle(protocol.TypeLogsUnsubscribe, func(context.Context, protocol.Envelope, func(string)) (any, error) {
		removed.Store(true)
		return nil, nil
	})
	s.l.Handle(protocol.TypeLogsQuery, func(context.Context, protocol.Envelope, func(string)) (any, error) { return "query", nil })
	s.wg.Go(s.runSubscriptions)
	s.dispatchTransient(protocol.Envelope{ID: "subscribe", Type: protocol.TypeLogsSubscribe})
	linkReceive(t, entered)
	s.dispatchTransient(protocol.Envelope{ID: "unsubscribe", Type: protocol.TypeLogsUnsubscribe})
	s.dispatchTransient(protocol.Envelope{ID: "query", Type: protocol.TypeLogsQuery})
	if e := peerFrame(t, peer); e.ReplyTo != "query" || removed.Load() {
		t.Fatalf("query serialized with subscriptions, or unsubscribe ran early: %+v", e)
	}
	unblock()
	if e := peerFrame(t, peer); e.Type != protocol.TypeResult || e.ReplyTo != "subscribe" || e.Error != nil {
		t.Fatalf("expected written subscribe result: %+v", e)
	}
	if err := linkReceive(t, cancelResults); !errors.Is(err, context.Canceled) {
		t.Fatalf("send ignored caller cancellation: %v", err)
	}
	if e := peerFrame(t, peer); e.Type != protocol.Type("logs.chunk") || string(e.Payload) != `"first chunk"` {
		t.Fatalf("expected first chunk after successful result: %+v", e)
	}
	if e := peerFrame(t, peer); e.ReplyTo != "unsubscribe" || callbacks.Load() != 1 {
		t.Fatalf("unsubscribe order or callback count: %+v / %d", e, callbacks.Load())
	}
	// After reconnect, a retained sender belongs to its original socket, not l.sess.
	oldSend := linkReceive(t, sends)
	s.cancel(nil)
	fresh, _ := newTransientTestSession(t)
	s.l.mu.Lock()
	s.l.sess = fresh
	s.l.mu.Unlock()
	if err := oldSend(t.Context(), protocol.Type("logs.chunk"), "stale"); !errors.Is(err, context.Canceled) {
		t.Fatalf("stale send: %v", err)
	}
}

type panicPayload struct{}

func (panicPayload) MarshalJSON() ([]byte, error) { panic("marshal panic") }

func TestTransientCallbackFailureAndPanic(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                                     string
		payload                                  any
		err                                      error
		panicHandler, disconnect, expectCallback bool
	}{
		{name: "handler-error", err: errors.New("failure")},
		{name: "handler-panic", panicHandler: true},
		{name: "encoder-panic", payload: panicPayload{}, expectCallback: true},
		{name: "encoder-error", payload: make(chan int), expectCallback: true},
		{name: "oversized", payload: strings.Repeat("x", protocol.MaxMessageBytes), expectCallback: true},
		{name: "write-failure", disconnect: true, expectCallback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, peer := newTransientTestSession(t)
			var calls []bool
			s.l.HandleTransient(protocol.TypeLogsSubscribe, func(context.Context, protocol.Envelope, SessionSend) (any, func(bool), error) {
				if tc.panicHandler {
					panic("handler panic")
				}
				if tc.disconnect {
					s.conn.CloseNow()
				} // real failure on result write, not in the handler
				return tc.payload, func(written bool) { calls = append(calls, written); panic("after-result panic") }, tc.err
			})
			s.runTransient(protocol.Envelope{ID: "sub", Type: protocol.TypeLogsSubscribe})
			if tc.expectCallback && (len(calls) != 1 || calls[0]) || !tc.expectCallback && len(calls) != 0 {
				t.Fatalf("afterResult calls: %v", calls)
			}
			if !tc.disconnect {
				if e := peerFrame(t, peer); e.Error == nil || e.ReplyTo != "sub" || !json.Valid(e.Payload) {
					t.Fatalf("expected matching error result: %+v", e)
				}
			}
		})
	}
}

type marshalSignal chan struct{}

func (m marshalSignal) MarshalJSON() ([]byte, error) {
	close(m)
	return []byte("null"), nil
}

func TestSessionSendHonorsCancellationWhileWriterBusy(t *testing.T) {
	t.Parallel()
	for _, stopSession := range []bool{false, true} {
		name := "caller"
		if stopSession {
			name = "session"
		}
		t.Run(name, func(t *testing.T) {
			s, peer := newTransientTestSession(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			writer, err := s.conn.Writer(t.Context(), websocket.MessageText)
			if err != nil {
				t.Fatal(err)
			}
			written := make(chan error, 1)
			started := make(marshalSignal)
			s.wg.Go(func() { written <- s.sendBound(ctx, protocol.Type("logs.chunk"), started) })
			linkReceive(t, (<-chan struct{})(started))
			// Give the second sender time to enter the write, not just check a pre-canceled context.
			select {
			case err := <-written:
				t.Fatalf("send did not wait for the busy writer: %v", err)
			case <-time.After(25 * time.Millisecond):
			}
			if stopSession {
				s.cancel(nil)
			} else {
				cancel()
			}
			select {
			case err := <-written:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("blocked send: %v", err)
				}
			case <-time.After(750 * time.Millisecond):
				t.Fatal("blocked send did not respect cancellation")
			}
			peer.CloseNow()
			s.conn.CloseNow()
			_ = writer.Close()
		})
	}
}
