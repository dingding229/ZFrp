package link

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/node/nodetest"
)

func linkReceive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for link")
		var zero T
		return zero
	}
}

func TestTrafficUsesWelcomedSessionSnapshotAndOriginalIDs(t *testing.T) {
	t.Parallel()
	type confirmation struct {
		connection TrafficSession
		id         string
	}
	acks := make(chan confirmation, 8)
	reports := make(chan []protocol.InstanceReport, 8)
	received := make(chan protocol.Envelope, 8)
	p := nodetest.New(t, func(m *node.Module) {
		m.OnConnect(func(_ context.Context, _ string, h protocol.Hello) error {
			reports <- h.Instances
			return nil
		})
		m.Handle(protocol.TypeStatsBatch, func(_ context.Context, _ string, e protocol.Envelope) error {
			received <- e
			return nil
		})
	})
	var generation atomic.Int32
	generation.Store(1)
	d := newDevice(t, p.URL, p.Code("agent", ""), func(l *Link) {
		l.timing.backoffMin, l.timing.backoffMax = 160*time.Millisecond, 160*time.Millisecond
		l.Reports(func() []protocol.InstanceReport {
			return []protocol.InstanceReport{{InstanceID: "s", Kind: protocol.KindFRPS}, {InstanceID: "c", Kind: protocol.KindFRPC}}
		})
		l.PrepareHello(func(r []protocol.InstanceReport) ([]protocol.InstanceReport, error) {
			r[0].StreamID = fmt.Sprintf("str_%d", generation.Load())
			return r, nil
		})
		l.OnAck(func(s TrafficSession, id string) { acks <- confirmation{s, id} })
	}).start().online(p)
	var old TrafficSession
	eventually(t, "welcomed session", func() bool { var ok bool; old, ok = d.link.TrafficSession(); return ok })
	if got := linkReceive(t, reports); len(got) != 2 || got[0].StreamID != "str_1" {
		t.Fatalf("first hello: %+v", got)
	}
	d.link.Emit(protocol.Event{Level: protocol.LevelInfo, Type: "event-test", Message: "event"})
	eventually(t, "event outbox ACK", func() bool {
		d.link.outbox.mu.Lock()
		defer d.link.outbox.mu.Unlock()
		return len(d.link.outbox.items) == 0
	})
	batch := func(id, stream string) protocol.Envelope {
		t.Helper()
		e, err := protocol.NewEnvelope(id, protocol.TypeStatsBatch, "", protocol.StatsBatch{InstanceID: "s", StreamID: stream, Sequence: 1})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	send := func(s TrafficSession, e protocol.Envelope) {
		t.Helper()
		if err := s.SendBatch(t.Context(), e); err != nil {
			t.Fatal(err)
		}
		if got := linkReceive(t, received); got.ID != e.ID || string(got.Payload) != string(e.Payload) {
			t.Fatalf("rewrote the collector's envelope: %+v", got)
		}
		if got := linkReceive(t, acks); got != (confirmation{s, e.ID}) {
			t.Fatalf("misrouted acknowledgement: %+v", got)
		}
	}
	send(old, batch("collector-original", "str_1"))
	generation.Store(2)
	start := time.Now()
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if old.RequestReconnect() {
				accepted.Add(1)
			}
		})
	}
	wg.Wait()
	if accepted.Load() != 1 {
		t.Fatalf("accepted %d requests", accepted.Load())
	}
	linkReceive(t, old.Done())
	if got := linkReceive(t, reports); got[0].StreamID != "str_2" || time.Since(start) < 60*time.Millisecond {
		t.Fatalf("new hello without correct reports/backoff: %+v (%s)", got, time.Since(start))
	}
	var fresh TrafficSession
	eventually(t, "new welcomed session", func() bool { var ok bool; fresh, ok = d.link.TrafficSession(); return ok && fresh != old })
	// The collector captured old before reconnect but only reads its binding after
	// the new connection was published. Mutating one copy must not affect either session.
	oldCopy := old.AnnouncedStreams()
	if oldCopy["s"] != "str_1" || len(oldCopy) != 1 || fresh.AnnouncedStreams()["s"] != "str_2" {
		t.Fatal("hello bindings mixed across sessions")
	}
	oldCopy["s"] = "mutated"
	if old.AnnouncedStreams()["s"] != "str_1" {
		t.Fatal("binding map not isolated")
	}
	if old.RequestReconnect() || fresh.RequestReconnect() {
		t.Fatal("stale or rapid repeated reconnect accepted")
	}
	if err := old.SendBatch(t.Context(), batch("stale", "str_1")); !errors.Is(err, ErrOffline) {
		t.Fatalf("stale session did not fail explicitly: %v", err)
	}
	send(fresh, batch("collector-next", "str_2"))
}
