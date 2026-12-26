package stats

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/link"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/agent/state"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/node/nodetest"
)

var errStaleConnection = errors.New("test: replaced connection")

type testGateway struct {
	node.Gateway
	hello node.ConnectHandler
	batch node.MessageHandler
}

func (g *testGateway) OnConnect(h node.ConnectHandler) { g.hello = h }
func (g *testGateway) Handle(kind protocol.Type, h node.MessageHandler) {
	if kind == protocol.TypeStatsBatch {
		g.batch = h
	}
}

// Get a real connection identity with the callback's own cancellation removed
// for reuse in synchronous, fault-injected module calls below.
func statsConnection(t *testing.T) (context.Context, func()) {
	t.Helper()
	callbacks := make(chan context.Context, 1)
	p := nodetest.New(t, func(n *node.Module) {
		n.OnConnect(func(ctx context.Context, _ string, _ protocol.Hello) error {
			select {
			case callbacks <- context.WithoutCancel(ctx):
			default:
			}
			return nil
		})
	})
	dir, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	panelURL, err := url.Parse(p.URL)
	if err != nil {
		t.Fatal(err)
	}
	l, err := link.New(link.Options{Dir: dir, PanelURL: panelURL, EnrollCode: p.Code("stats-test", ""),
		Log: slog.New(slog.DiscardHandler), BootID: "boot-test"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); _ = l.Run(ctx) }()
	stop := func() { cancel(); <-done }
	t.Cleanup(stop)
	select {
	case cb := <-callbacks:
		if _, ok := node.ConnectionFromContext(cb); !ok {
			t.Fatal("missing connection identity")
		}
		return cb, stop
	case <-time.After(10 * time.Second):
		t.Fatal("no connection callback")
		return nil, nil
	}
}

func TestHelloSwitchReconnectAndLateSamples(t *testing.T) {
	seed, _ := testModule(t, "UTC")
	d := seed.Deps
	type generationKey struct{}
	generation := 1
	d.Connections = gateFunc(func(ctx context.Context, n string, f func() error) error {
		if ctx.Value(generationKey{}) != generation {
			return errStaleConnection
		}
		return f()
	})
	var warnings []protocol.Event
	d.Warnings = warningFunc(func(nodeID string, e protocol.Event) {
		if nodeID != "server" || e.Level != protocol.LevelWarning || (e.Type != "stats.hello_failed" && e.InstanceID != "s1") {
			t.Errorf("unexpected warning: node=%s %+v", nodeID, e)
		}
		warnings = append(warnings, e)
	})
	g := &testGateway{}
	d.Gateway = g
	m := New(d)
	if g.hello == nil || g.batch == nil {
		t.Fatal("missing hello or batch registration")
	}
	conn := func(n int) context.Context { return context.WithValue(t.Context(), generationKey{}, n) }
	hello := func(ctx context.Context, nodeID, stream string) error {
		return g.hello(ctx, nodeID, protocol.Hello{Instances: []protocol.InstanceReport{report("s1", stream)}})
	}
	// Use a stable timestamp for the sample day and query even if midnight
	// falls between batches. The server day and frps epoch remain unchanged.
	now := time.Now().UTC().Truncate(time.Second)
	send := func(ctx context.Context, stream string, sequence, in, out int64) error {
		b := protocol.StatsBatch{InstanceID: "s1", StreamID: stream, Sequence: sequence, Epoch: "same-frps", ServerDay: now.Format(time.DateOnly), SampledAt: now,
			Proxies: []protocol.ProxySample{{Name: "t1", TodayIn: in, TodayOut: out}}}
		env, err := protocol.NewEnvelope("test-batch", protocol.TypeStatsBatch, "", b)
		if err != nil {
			t.Fatal(err)
		}
		return g.batch(ctx, "server", env)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	assertStream := func(id string, seq int64, retired bool) {
		t.Helper()
		var got int64
		var retiredAt sql.NullInt64
		err := m.DB.QueryRowContext(t.Context(), `SELECT last_sequence,retired_at FROM traffic_streams WHERE frps_id='s1' AND stream_id=?`, id).Scan(&got, &retiredAt)
		if err != nil || got != seq || retiredAt.Valid != retired {
			t.Fatalf("stream %s: last=%d retired=%v err=%v", id, got, retiredAt.Valid, err)
		}
	}
	// A frps created after the handshake may establish its first stream via a sample.
	must(send(conn(1), "old", 4, 100, 30))
	if err := send(conn(1), "unannounced", 1, 500, 500); !errors.Is(err, errUnconfirmedStream) {
		t.Fatalf("unknown stream should remain unacknowledged, got %v", err)
	}
	assertStream("old", 4, false)
	var count int
	if err := m.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM traffic_streams`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("sample changed streams: rows=%d err=%v", count, err)
	}
	generation = 2
	must(hello(conn(2), "client", "foreign")) // not owned; cannot switch
	assertStream("old", 4, false)
	must(hello(conn(2), "server", "new"))
	assertStream("old", 4, true)
	assertStream("new", 0, false)
	if err := send(conn(1), "old", 5, 999, 999); !errors.Is(err, errStaleConnection) {
		t.Fatalf("old connection could ACK: %v", err)
	}
	if err := m.handleConnect(conn(1), "server", protocol.Hello{Instances: []protocol.InstanceReport{report("s1", "stale-hello")}}); !errors.Is(err, errStaleConnection) {
		t.Fatalf("old hello could reconcile: %v", err)
	}
	must(send(conn(2), "old", 5, 999, 999)) // unexpected stream on live connection is ACKed but not counted
	must(send(conn(2), "new", 1, 140, 75))  // unchanged date/epoch, only +40/+45
	generation = 3
	must(hello(conn(3), "server", "new")) // same stream after reconnect keeps dedup state
	assertStream("new", 1, false)
	must(send(conn(3), "new", 1, 140, 75))
	must(hello(conn(3), "server", "old")) // operator restored older local state, cannot reactivate
	assertStream("old", 4, true)
	assertStream("new", 1, false)
	must(send(conn(3), "new", 2, 180, 95))
	got, measured, err := m.TotalMeasured(t.Context(), Scope{TunnelID: "t1"}, now.Add(-time.Second), now.Add(time.Second))
	if err != nil || !measured || got != (Traffic{180, 95}) {
		t.Fatalf("same-process stream changes miscounted: %+v, %v, %v", got, measured, err)
	}
	if len(warnings) != 3 || warnings[0].Type != "stats.hello_failed" || warnings[1].Type != "stats.stream_mismatch" || warnings[2].Type != "stats.retired_stream" {
		t.Fatalf("warnings: %+v", warnings)
	}
}

func TestHelloRollsBackRetirementIfNewStreamCannotBeInserted(t *testing.T) {
	m, _ := testModule(t, "UTC")
	h := func(s string) error {
		return m.handleConnect(t.Context(), "server", protocol.Hello{Instances: []protocol.InstanceReport{report("s1", s)}})
	}
	if err := h("first"); err != nil {
		t.Fatal(err)
	}
	sqlOK(t, m, `CREATE TRIGGER reject_stream BEFORE INSERT ON traffic_streams WHEN NEW.stream_id='next' BEGIN SELECT RAISE(ABORT,'forced'); END`)
	if err := h("next"); err == nil {
		t.Fatal("expected insert failure")
	}
	var id string
	if err := m.DB.QueryRowContext(t.Context(), `SELECT stream_id FROM traffic_streams WHERE frps_id='s1' AND retired_at IS NULL`).Scan(&id); err != nil || id != "first" {
		t.Fatalf("current stream=%s err=%v", id, err)
	}
}

func TestFailedOptionalHelloRetriesWithoutLosingSample(t *testing.T) {
	seed, _ := testModule(t, "UTC")
	d := seed.Deps
	g := &testGateway{}
	d.Gateway = g
	m := New(d)
	ctx, _ := statsConnection(t)
	now := time.Now().UTC()
	b := protocol.StatsBatch{InstanceID: "s1", StreamID: "old", Sequence: 1, Epoch: "p", ServerDay: now.Format(time.DateOnly), SampledAt: now, Proxies: []protocol.ProxySample{{Name: "t1", TodayIn: 30}}}
	send := func() error {
		e, err := protocol.NewEnvelope("sample", protocol.TypeStatsBatch, "", b)
		if err != nil {
			return err
		}
		return g.batch(ctx, "server", e)
	}
	if err := send(); err != nil {
		t.Fatal(err)
	}
	sqlOK(t, m, `CREATE TRIGGER stop_hello BEFORE INSERT ON traffic_streams WHEN NEW.stream_id='new' BEGIN SELECT RAISE(ABORT,'offline write'); END`)
	if err := g.hello(ctx, "server", protocol.Hello{Instances: []protocol.InstanceReport{report("s1", "new")}}); err == nil {
		t.Fatal("failed hello must return its error for the optional gateway handler")
	}
	b.StreamID = "new"
	b.Proxies[0].TodayIn = 75
	if err := send(); err == nil {
		t.Fatal("unreconciled sample would be ACKed and lost")
	}
	sqlOK(t, m, `DROP TRIGGER stop_hello`)
	for range 2 {
		if err := send(); err != nil {
			t.Fatal(err)
		}
	}
	v, err := m.Total(t.Context(), Scope{}, now.Add(-time.Second), now.Add(time.Second))
	if err != nil || v.BytesIn != 75 {
		t.Fatalf("failed hello lost/doubled data: %+v %v", v, err)
	}
	var active string
	if err := m.DB.QueryRowContext(t.Context(), `SELECT stream_id FROM traffic_streams WHERE frps_id='s1' AND retired_at IS NULL`).Scan(&active); err != nil || active != "new" {
		t.Fatalf("reconciliation did not settle: %s %v", active, err)
	}
}

func sendStreamSample(t *testing.T, g *testGateway, ctx context.Context, instance, stream, proxy string, in int64) error {
	t.Helper()
	now := time.Now().UTC()
	batch := protocol.StatsBatch{InstanceID: instance, StreamID: stream, Sequence: 1, Epoch: "p", ServerDay: now.Format(time.DateOnly), SampledAt: now, Proxies: []protocol.ProxySample{{Name: proxy, TodayIn: in}}}
	e, err := protocol.NewEnvelope("sample", protocol.TypeStatsBatch, "", batch)
	if err != nil {
		t.Fatal(err)
	}
	return g.batch(ctx, "server", e)
}

func TestHelloConnectionCheckFailureCanRecoverOnSameSocket(t *testing.T) {
	seed, _ := testModule(t, "UTC")
	d := seed.Deps
	g := &testGateway{}
	d.Gateway = g
	var logs bytes.Buffer
	d.Log = slog.New(slog.NewTextHandler(&logs, nil))
	ctx, _ := statsConnection(t)
	checkErr := errors.New("simulated connection lookup failure")
	var gateErr error
	d.Connections = gateFunc(func(_ context.Context, _ string, fn func() error) error {
		if gateErr != nil {
			return gateErr
		}
		return fn()
	})
	m := New(d)
	if err := sendStreamSample(t, g, ctx, "s1", "old", "t1", 30); err != nil {
		t.Fatal(err)
	}
	gateErr = checkErr
	helloCtx, cancel := context.WithTimeout(ctx, time.Second)
	err := g.hello(helloCtx, "server", protocol.Hello{Instances: []protocol.InstanceReport{report("s1", "new")}})
	cancel()
	if err == nil {
		t.Fatal("expected a failed optional handshake")
	}
	if !strings.Contains(logs.String(), checkErr.Error()) {
		t.Fatalf("missing reason in handshake log: %s", logs.String())
	}
	if err := sendStreamSample(t, g, ctx, "s1", "new", "t1", 75); !errors.Is(err, checkErr) {
		t.Fatalf("connection check was bypassed: %v", err)
	}
	gateErr = nil
	if err := sendStreamSample(t, g, context.WithValue(ctx, struct{}{}, "batch callback"), "s1", "new", "t1", 75); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	got, err := m.Total(t.Context(), Scope{}, now.Add(-time.Hour), now.Add(time.Second))
	if err != nil || got.BytesIn != 75 {
		t.Fatalf("recovery duplicated or lost traffic: %+v %v", got, err)
	}
}

func TestFailedMultiFrpsHelloRetriesAndCannotCrossConnections(t *testing.T) {
	seed, _ := testModule(t, "UTC")
	d := seed.Deps
	g := &testGateway{}
	d.Gateway = g
	d.Servers = testServers{owners: map[string]string{"s1": "server", "s2": "server"}}
	old, cancelOld := statsConnection(t)
	active, _ := node.ConnectionFromContext(old)
	d.Connections = gateFunc(func(ctx context.Context, _ string, fn func() error) error {
		conn, _ := node.ConnectionFromContext(ctx)
		if conn != active || ctx.Err() != nil {
			return errStaleConnection
		}
		return fn()
	})
	m := New(d)
	sqlOK(t, m, `INSERT INTO instances(id,node_id,kind,name,desired_version,created_at,updated_at) VALUES ('s2','server','frps','s2','0.72.1',0,0)`)
	sqlOK(t, m, `INSERT INTO frps_servers(id,public_host,bind_port,auth_token_enc,created_at,updated_at) VALUES ('s2','host',7001,x'00',0,0)`)
	sqlOK(t, m, `CREATE TRIGGER stop_s2 BEFORE INSERT ON traffic_streams WHEN NEW.stream_id='new2' BEGIN SELECT RAISE(ABORT,'temporary'); END`)
	hello := func(ctx context.Context, one, two string, wantErr bool) {
		t.Helper()
		if err := g.hello(ctx, "server", protocol.Hello{Instances: []protocol.InstanceReport{report("s1", one), report("s2", two)}}); (err != nil) != wantErr {
			t.Fatalf("hello error = %v, want error: %v", err, wantErr)
		}
	}
	hello(old, "old1", "old2", false)
	hello(old, "new1", "new2", true)
	if err := sendStreamSample(t, g, old, "s1", "new1", "t1", 11); err == nil {
		t.Fatal("partial hello should not activate the first stream")
	}
	sqlOK(t, m, `DROP TRIGGER stop_s2`)
	for _, item := range []struct {
		instance, stream, proxy string
		in                      int64
	}{{"s1", "new1", "t1", 11}, {"s2", "new2", "t2", 13}} {
		if err := sendStreamSample(t, g, old, item.instance, item.stream, item.proxy, item.in); err != nil {
			t.Fatal(err)
		}
	}
	// Keep a new failed hello around while the connection is replaced; none of
	// its stream bindings can be applied by the new connection.
	sqlOK(t, m, `CREATE TRIGGER stop_replacement BEFORE INSERT ON traffic_streams WHEN NEW.stream_id='abandoned2' BEGIN SELECT RAISE(ABORT,'temporary'); END`)
	hello(old, "abandoned1", "abandoned2", true)
	cancelOld()
	oldConnection := active
	select {
	case <-oldConnection.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("old connection still live")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		m.pendingMu.Lock()
		p := m.pending[oldConnection]
		m.pendingMu.Unlock()
		if p == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pending hello not removed after disconnect")
		}
		time.Sleep(time.Millisecond)
	}
	replacement, _ := statsConnection(t)
	active, _ = node.ConnectionFromContext(replacement)
	sqlOK(t, m, `DROP TRIGGER stop_replacement`)
	hello(replacement, "final1", "final2", false)
	if err := sendStreamSample(t, g, replacement, "s1", "abandoned1", "t1", 999); !errors.Is(err, errUnconfirmedStream) {
		t.Fatalf("abandoned stream was authorized on new connection: %v", err)
	}
	if err := sendStreamSample(t, g, old, "s1", "abandoned1", "t1", 999); !errors.Is(err, errStaleConnection) {
		t.Fatalf("disconnected stream was accepted: %v", err)
	}
	if err := sendStreamSample(t, g, replacement, "s1", "final1", "t1", 21); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	got, err := m.Total(t.Context(), Scope{}, now.Add(-time.Hour), now.Add(time.Second))
	if err != nil || got.BytesIn != 34 {
		t.Fatalf("unexpected traffic after multi-frps recovery: %+v %v", got, err)
	}
}

func TestUnownedWarningsOncePerConnectionAndInstance(t *testing.T) {
	m, _ := testModule(t, "UTC")
	var warned []string
	m.Warnings = warningFunc(func(_ string, e protocol.Event) {
		warned = append(warned, e.InstanceID)
	})
	old, stop := statsConnection(t)
	for _, id := range []string{"s1", "s1", "s2", "s2"} {
		m.warnUnownedBatch(old, "server", id)
	}
	stop()
	fresh, _ := statsConnection(t)
	m.warnUnownedBatch(fresh, "server", "s1")
	m.warnUnownedBatch(fresh, "server", "s1")
	if got := strings.Join(warned, ","); got != "s1,s2,s1" {
		t.Fatalf("错误的连接内限频: %s", got)
	}
}
