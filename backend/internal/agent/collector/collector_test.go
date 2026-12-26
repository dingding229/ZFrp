package collector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"

	"strings"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

type sourceFunc func(context.Context) ([]Target, error)

func (f sourceFunc) FrpsTargets(ctx context.Context) ([]Target, error) { return f(ctx) }

func openQueue(t *testing.T, dir string) *Queue {
	t.Helper()
	q, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return q
}
func batch(epoch, day string, n int64) protocol.StatsBatch {
	return protocol.StatsBatch{InstanceID: "s1", Epoch: epoch, ServerDay: day, SampledAt: time.Now(), Proxies: []protocol.ProxySample{{Name: "t1", TodayIn: n}}}
}
func heads(t *testing.T, q *Queue) []protocol.Envelope {
	t.Helper()
	bound := map[string]string{}
	for k, v := range q.Streams() {
		bound[k] = v.ID
	}
	es, err := q.Ready(bound)
	if err != nil {
		t.Fatal(err)
	}
	return es
}
func decoded(t *testing.T, e protocol.Envelope) protocol.StatsBatch {
	t.Helper()
	b, err := protocol.Decode[protocol.StatsBatch](e)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDurableQueueAndDateRollback(t *testing.T) {
	dir := t.TempDir()
	q := openQueue(t, dir)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(q.Record(batch("r1", "2026-11-02", 3)))
	no, err := q.Ready(map[string]string{"s1": "wrong"})
	if err != nil || len(no) != 0 {
		t.Fatal("unbound stream offered")
	}
	first := heads(t, q)[0]
	must(q.Record(batch("r1", "2026-11-01", 5)))
	must(q.Record(batch("r1", "2026-11-02", 8)))
	must(q.Record(batch("r1", "2026-11-03", 1)))
	must(q.Record(batch("r2", "2026-11-03", 2)))
	q = openQueue(t, dir)
	got := heads(t, q)
	if len(got) != 1 || got[0].ID != first.ID || !got[0].SentAt.Equal(first.SentAt) || string(got[0].Payload) != string(first.Payload) {
		t.Fatalf("replay mutated: %+v %+v", first, got)
	}
	must(q.Confirm("unknown"))
	must(q.Confirm(first.ID))
	for _, seq := range []int64{3, 4, 5} {
		one := heads(t, q)
		if len(one) != 1 {
			t.Fatalf("heads = %v", one)
		}
		b := decoded(t, one[0])
		if b.Sequence != seq || b.StreamID != decoded(t, first).StreamID {
			t.Fatalf("wrong batch %+v", b)
		}
		if seq == 3 && (b.ServerDay != "2026-11-02" || b.Proxies[0].TodayIn != 8) {
			t.Fatalf("rollback sample %+v", b)
		}
		must(q.Confirm(one[0].ID))
	}
	q = openQueue(t, dir)
	if len(heads(t, q)) != 0 {
		t.Fatal("acknowledged batch resurrected")
	}
	must(q.Record(batch("r2", "2026-11-03", 6)))
	if got := decoded(t, heads(t, q)[0]); got.Sequence != 6 || got.StreamID != decoded(t, first).StreamID {
		t.Fatalf("lost sequence after empty restart: %+v", got)
	}
}

func TestQueueBoundPreservesOfferedAndReset(t *testing.T) {
	q := openQueue(t, t.TempDir())
	for i := 0; i < maxPending+7; i++ {
		b := batch(time.Unix(int64(i), 0).String(), "2026-11-02", 1)
		if err := q.Record(b); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			heads(t, q)
		}
	}
	if len(q.state.Pending) != maxPending || q.Dropped() != 7 {
		t.Fatalf("queue=%d dropped=%d", len(q.state.Pending), q.Dropped())
	}
	if got := decoded(t, heads(t, q)[0]).Sequence; got != 1 {
		t.Fatalf("offered item lost: seq %d", got)
	}
}

func TestPollOnlyUsesCompleteCurrentLoopbackSnapshot(t *testing.T) {
	q := openQueue(t, t.TempDir())
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "u" || p != "p" {
			w.WriteHeader(401)
			return
		}
		if fail && strings.HasSuffix(r.URL.Path, "udp") {
			w.WriteHeader(503)
			return
		}
		proxies := []map[string]any{}
		if r.URL.Path == "/api/proxy/tcp" {
			proxies = append(proxies, map[string]any{"name": "tun_real", "todayTrafficIn": 15, "todayTrafficOut": 30, "curConns": -1, "status": "offline"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"proxies": proxies})
	}))
	defer srv.Close()
	target := Target{InstanceID: "s1", Epoch: "r1", Address: strings.TrimPrefix(srv.URL, "http://"), User: "u", Password: "p"}
	c := Collector{Queue: q, Source: sourceFunc(func(context.Context) ([]Target, error) { return []Target{target}, nil })}
	if err := c.Poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := decoded(t, heads(t, q)[0])
	if len(got.Proxies) != 1 || got.Proxies[0].TodayOut != 30 || got.Proxies[0].CurrentConns != 0 {
		t.Fatalf("wrong snapshot %+v", got)
	}
	fail = true
	if err := c.Poll(t.Context()); err == nil || q.Streams()["s1"].Sequence != 1 {
		t.Fatalf("partial snapshot persisted: %v", err)
	}
	fail = false
	calls := 0
	c.Source = sourceFunc(func(context.Context) ([]Target, error) {
		calls++
		v := target
		if calls > 1 {
			v.Epoch = "r2"
		}
		return []Target{v}, nil
	})
	if err := c.Poll(t.Context()); err == nil || q.Streams()["s1"].Sequence != 1 {
		t.Fatalf("old epoch was recorded: %v", err)
	}
	target.Address = "192.0.2.2:7500"
	if _, err := readProxies(t.Context(), target); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("non-loopback endpoint was queried: %v", err)
	}
}

func TestOfflineCompactionKeepsProxyDisappearance(t *testing.T) {
	q := openQueue(t, t.TempDir())
	before := batch("p", "2026-11-02", 10)
	missing := before
	missing.Proxies = nil
	after := batch("p", "2026-11-02", 30)
	for _, b := range []protocol.StatsBatch{before, missing, after} {
		if err := q.Record(b); err != nil {
			t.Fatal(err)
		}
	}
	for i, n := range []int{1, 0, 1} {
		es := heads(t, q)
		if len(es) != 1 {
			t.Fatalf("snapshot %d missing", i)
		}
		if got := len(decoded(t, es[0]).Proxies); got != n {
			t.Fatalf("snapshot %d has %d proxies; want %d", i, got, n)
		}
		if err := q.Confirm(es[0].ID); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPrepareHelloAndReconnectPacing(t *testing.T) {
	dir := t.TempDir()
	q := openQueue(t, dir)
	st, err := q.EnsureStream("s1")
	if err != nil || st == "" || q.Streams()["s1"].Sequence != 0 {
		t.Fatalf("stream=%+v err=%v", st, err)
	}
	q = openQueue(t, dir)
	reports, bound, err := q.PrepareHello([]protocol.InstanceReport{{InstanceID: "s1", Kind: protocol.KindFRPS}, {InstanceID: "client", Kind: protocol.KindFRPC}})
	if err != nil || reports[0].StreamID != st || len(bound) != 1 {
		t.Fatalf("hello: %+v %+v %v", reports, bound, err)
	}
	b := batch("run", "2026-12-01", 1)
	b.InstanceID = "s2"
	if err := q.Record(b); err != nil {
		t.Fatal(err)
	}
	if got, err := q.Ready(bound); err != nil || len(got) != 0 {
		t.Fatalf("unannounced flow offered: %+v %v", got, err)
	}
	now := time.Now()
	accept := func() bool { return true }
	if q.RequestReconnect(bound, now, func() bool { return false }) {
		t.Fatal("rejected reconnect consumed the attempt")
	}
	if !q.RequestReconnect(bound, now, accept) || q.RequestReconnect(bound, now.Add(time.Minute), accept) {
		t.Fatal("a pending stream should request exactly one reconnect")
	}
	b.InstanceID = "s3"
	if err := q.Record(b); err != nil {
		t.Fatal(err)
	}
	if q.RequestReconnect(bound, now.Add(time.Second), accept) || !q.RequestReconnect(bound, now.Add(time.Minute), accept) {
		t.Fatal("reconnect rate limit did not apply across streams")
	}
}

func TestFloodingInstanceEvictsItsOwnHistoryAndReportsDrop(t *testing.T) {
	q := openQueue(t, t.TempDir())
	old := batch("old", "2026-12-01", 1)
	old.InstanceID = "quiet"
	if err := q.Record(old); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxPending+1; i++ {
		if err := q.Record(batch(time.Unix(int64(i), 0).String(), "2026-12-02", 1)); err != nil {
			t.Fatal(err)
		}
	}
	got := heads(t, q)
	if len(got) != 2 || decoded(t, got[0]).InstanceID != "quiet" || q.Dropped() != 2 {
		t.Fatalf("quiet instance lost: %v (drop=%d)", got, q.Dropped())
	}
	var events []protocol.Event
	c := Collector{Queue: q, EmitWarning: func(e protocol.Event) error { events = append(events, e); return nil }}
	if err := c.emitDrops(); err != nil {
		t.Fatal(err)
	}
	q = openQueue(t, filepath.Dir(q.path))
	c.Queue = q
	c.lastNotice = time.Time{}
	if err := c.emitDrops(); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Detail["dropped"] != "2" {
		t.Fatalf("drop reports: %+v", events)
	}
}

func TestPruneRemovedAndPartialHelloWhenFull(t *testing.T) {
	dir := t.TempDir()
	q := openQueue(t, dir)
	for i := range maxStreams {
		if _, err := q.EnsureStream(fmt.Sprintf("server-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"server-0", "server-1"} {
		b := batch("run", "2026-12-01", 100)
		b.InstanceID = id
		if err := q.Record(b); err != nil {
			t.Fatal(err)
		}
	}
	input := []protocol.InstanceReport{{InstanceID: "new", Kind: protocol.KindFRPS}, {InstanceID: "server-1", Kind: protocol.KindFRPS}}
	reports, bound, err := q.PrepareHello(input)
	if err == nil || reports[0].StreamID != "" || reports[1].StreamID == "" || len(bound) != 1 {
		t.Fatalf("单个流超限阻塞其他流: %+v %+v %v", reports, bound, err)
	}
	ready, err := q.Ready(bound)
	if err != nil || len(ready) != 1 {
		t.Fatalf("已有流不能发送: %+v %v", ready, err)
	}
	if err := q.PruneRemoved(func(id string) bool { return id == "server-0" }); err != nil {
		t.Fatal(err)
	}
	q = openQueue(t, dir)
	if _, ok := q.Streams()["server-0"]; ok {
		t.Fatal("已移除的实例仍占流位置")
	}
	if len(q.state.Pending) != 1 || q.state.Pending[0].Batch.InstanceID != "server-1" || !q.state.Pending[0].Offered {
		t.Fatalf("清理影响了存续流或残留已移除流的批次: %+v", q.state.Pending)
	}
	if _, bound, err := q.PrepareHello(input); err != nil || len(bound) != 2 {
		t.Fatalf("清理后仍无法宣告新流: %+v %v", bound, err)
	}
}

func TestProductionSamplingIntervalAndE2EOverride(t *testing.T) {
	if got := configuredInterval(e2eSampleInterval); got != 30*time.Second {
		t.Fatalf("normal build sample interval = %s, want 30s", got)
	}
	for _, value := range []string{"", "invalid", "0s", "-5s"} {
		if got := configuredInterval(value); got != 30*time.Second {
			t.Errorf("sample interval for %q = %s, want 30s", value, got)
		}
	}
	if got := configuredInterval("5s"); got != 5*time.Second {
		t.Errorf("E2E sample interval = %s, want 5s", got)
	}
}
