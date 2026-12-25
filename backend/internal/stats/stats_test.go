package stats

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/frps"
	"github.com/dingding229/ZFrp/backend/internal/settings"
	"github.com/dingding229/ZFrp/backend/internal/store"
	"github.com/dingding229/ZFrp/backend/internal/tunnel"
)

type testSettings settings.Settings

func (s testSettings) Get(context.Context) (settings.Settings, error) {
	return settings.Settings(s), nil
}

type testTunnels map[string]tunnel.Ref

func (ts testTunnels) Lookup(_ context.Context, ids []string) (map[string]tunnel.Ref, error) {
	out := map[string]tunnel.Ref{}
	for _, id := range ids {
		if v, ok := ts[id]; ok {
			out[id] = v
		}
	}
	return out, nil
}
func (ts testTunnels) List(context.Context) ([]tunnel.Ref, error) {
	return nil, errors.New("lookup expected")
}

type gateFunc func(context.Context, string, func() error) error

func (g gateFunc) WithCurrentConnection(ctx context.Context, nodeID string, f func() error) error {
	return g(ctx, nodeID, f)
}

type testServers struct {
	frps.Service
	owners map[string]string
}

func (s testServers) Get(_ context.Context, _ store.Querier, id string) (frps.Server, error) {
	owner, ok := s.owners[id]
	if !ok {
		return frps.Server{}, apierr.NotFound("frps")
	}
	return frps.Server{ID: id, NodeID: owner, Name: "name-" + id}, nil
}

type warningFunc func(string, protocol.Event)

func (f warningFunc) RecordEvent(_ context.Context, nodeID string, e protocol.Event) error {
	f(nodeID, e)
	return nil
}

func report(id, stream string) protocol.InstanceReport {
	return protocol.InstanceReport{InstanceID: id, Kind: protocol.KindFRPS, StreamID: stream}
}

func testModule(t *testing.T, tz string) (*Module, testTunnels) {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "stats.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	ts := testTunnels{"t1": {ID: "t1", FrpsID: "s1", NodeID: "client", Name: "tunnel 1"}, "t2": {ID: "t2", FrpsID: "s2", NodeID: "other", Name: "tunnel 2"}}
	m := New(Deps{DB: db, Bus: events.NewBus(), Tunnels: ts, Settings: testSettings{Timezone: tz, HourlyStatsDays: 7, DailyStatsDays: 30},
		Servers:     testServers{owners: map[string]string{"s1": "server"}},
		Connections: gateFunc(func(_ context.Context, _ string, f func() error) error { return f() }),
	})
	sqlOK(t, m, `INSERT INTO nodes(id,name,role,created_at,updated_at) VALUES ('server','server','frps',0,0),('client','client','frpc',0,0)`)
	sqlOK(t, m, `INSERT INTO instances(id,node_id,kind,name,desired_version,created_at,updated_at) VALUES ('s1','server','frps','s1','0.72.1',0,0)`)
	sqlOK(t, m, `INSERT INTO frps_servers(id,public_host,bind_port,auth_token_enc,created_at,updated_at) VALUES ('s1','host',7000,x'00',0,0)`)
	return m, ts
}

func sqlOK(t *testing.T, m *Module, q string) {
	t.Helper()
	if _, err := m.DB.ExecContext(t.Context(), q); err != nil {
		t.Fatal(err)
	}
}
func at(s string) time.Time {
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return v
}

func TestCumulativeSequenceResetsAndHistory(t *testing.T) {
	m, ts := testModule(t, "UTC")
	now := at("2026-11-02T03:00:00Z")
	put := func(stream, epoch, day, clock string, seq, in, out int64, present bool) error {
		t.Helper()
		b := protocol.StatsBatch{InstanceID: "s1", StreamID: stream, Sequence: seq, Epoch: epoch, ServerDay: day, SampledAt: at(clock)}
		if present {
			b.Proxies = []protocol.ProxySample{{Name: "t1", TodayIn: in, TodayOut: out, CurrentConns: 3}, {Name: "t2", TodayIn: 999}}
		}
		return m.ingest(t.Context(), "server", b, now)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(put("a", "p1", "2026-11-01", "2026-11-01T20:05:00Z", 1, 100, 50, true))
	must(put("a", "p1", "2026-11-01", "2026-11-01T20:06:00Z", 3, 140, 80, true))
	must(put("a", "p1", "2026-11-01", "2026-11-01T20:06:00Z", 3, 140, 80, true))
	must(put("a", "p1", "2026-11-01", "2026-11-01T20:07:00Z", 2, 120, 60, true))
	// A later sequence sampled during a rollback is still accepted and bucketed at its reported hour.
	must(put("a", "p1", "2026-11-01", "2026-11-01T19:00:00Z", 4, 160, 100, true))
	must(put("a", "p1", "2026-11-02", "2026-11-02T00:01:00Z", 5, 20, 10, true))
	must(put("a", "p2", "2026-11-02", "2026-11-02T00:31:00Z", 6, 7, 5, true))
	// Agent state lost, but frps kept running. The stream changes, not the counter baseline.
	must(m.handleConnect(t.Context(), "server", protocol.Hello{Instances: []protocol.InstanceReport{report("s1", "b")}}))
	must(put("b", "p2", "2026-11-02", "2026-11-02T01:00:00Z", 1, 12, 8, true))
	must(put("a", "p1", "2026-11-01", "2026-11-01T20:10:00Z", 7, 999, 999, true)) // discard and ACK on current connection

	must(put("b", "p2", "2026-11-02", "2026-11-02T01:30:00Z", 2, 0, 0, false))
	must(put("b", "p2", "2026-11-02", "2026-11-02T02:00:00Z", 3, 50, 40, true))
	// Late final data for a deleted tunnel retains the historical node mapping.
	delete(ts, "t1")
	must(put("b", "p2", "2026-11-02", "2026-11-02T09:00:00Z", 4, 55, 44, true))
	got, measured, _, err := m.totalWithRangeAt(t.Context(), Scope{NodeID: "client", TunnelID: "t1"}, at("2026-11-01T00:00:00Z"), at("2026-11-03T00:00:00Z"), now)
	if err != nil || !measured || got != (Traffic{247, 162}) {
		t.Fatalf("total = %+v, measured=%v, err=%v", got, measured, err)
	}
	points, err := m.traffic(t.Context(), "hour", at("2026-11-02T01:10:00Z"), at("2026-11-02T04:00:00Z"), Scope{}, time.UTC)
	if err != nil || len(points.Points) != 3 || points.Points[0].BytesIn != 5 || points.Points[2].BytesIn != 5 || !points.Points[2].At.Equal(now) {
		t.Fatalf("points=%+v, err=%v", points, err)
	}
	top, err := m.topWithTable(t.Context(), "tunnel", 1, at("2026-11-01T00:00:00Z"), at("2026-11-03T00:00:00Z"), time.UTC, dayBuckets)
	if err != nil || len(top) != 1 || !top[0].Deleted || top[0].ID != "t1" || top[0].Traffic != got {
		t.Fatalf("top = %+v, %v", top, err)
	}
}

func TestCommitBeforeAckAndNotification(t *testing.T) {
	m, _ := testModule(t, "UTC")
	sub := m.Bus.Subscribe(2)
	defer sub.Close()
	m.Connections = gateFunc(func(_ context.Context, n string, f func() error) error {
		if n != "server" {
			return errStaleConnection
		}
		return f()
	})
	now := time.Now().UTC()
	b := protocol.StatsBatch{InstanceID: "s1", StreamID: "active", Sequence: 1, Epoch: "p", ServerDay: now.Format(time.DateOnly), SampledAt: now, Proxies: []protocol.ProxySample{{Name: "t1", TodayIn: 11}}}
	e, err := protocol.NewEnvelope("msg", protocol.TypeStatsBatch, "", b)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.handleBatch(t.Context(), "stale", e); !errors.Is(err, errStaleConnection) {
		t.Fatalf("stale source was accepted: %v", err)
	}
	sqlOK(t, m, `CREATE TRIGGER reject_daily BEFORE INSERT ON traffic_daily BEGIN SELECT RAISE(ABORT,'forced'); END`)
	if err := m.handleBatch(t.Context(), "server", e); err == nil {
		t.Fatal("gateway could acknowledge uncommitted batch")
	}
	for _, table := range []string{"traffic_hourly", "traffic_cursors", "traffic_streams"} {
		var count int
		if err := m.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s = %d, %v", table, count, err)
		}
	}
	select {
	case <-sub.C:
		t.Fatal("failed transaction published event")
	default:
	}
	sqlOK(t, m, `DROP TRIGGER reject_daily`)
	for range 2 {
		if err := m.handleBatch(t.Context(), "server", e); err != nil {
			t.Fatal(err)
		}
	}
	if len(sub.C) != 1 {
		t.Fatalf("got %d events", len(sub.C))
	}
}

func TestLocalDaysZeroVsMissingAndRetention(t *testing.T) {
	m, _ := testModule(t, "America/New_York")
	loc, _ := time.LoadLocation("America/New_York")
	now := at("2026-03-09T04:25:00Z")
	for i, s := range []string{"2026-03-08T04:59:00Z", "2026-03-08T05:00:00Z", "2026-03-09T03:59:00Z", "2026-03-09T04:00:00Z"} {
		tm := at(s)
		b := protocol.StatsBatch{InstanceID: "s1", StreamID: "a", Sequence: int64(i + 1), Epoch: "p", ServerDay: "2026-03-08", SampledAt: tm, Proxies: []protocol.ProxySample{{Name: "t1", TodayIn: int64(i / 2)}}}
		if err := m.ingest(t.Context(), "server", b, now); err != nil {
			t.Fatal(err)
		}
	}
	from, to := at("2026-03-07T16:00:00Z"), at("2026-03-10T04:00:00Z")
	got, err := m.traffic(t.Context(), "day", from, to, Scope{}, loc)
	if err != nil || len(got.Points) != 3 || got.Points[0].BytesIn != 0 || got.Points[1].BytesIn != 1 || got.Points[2].At.Sub(got.Points[1].At) != 23*time.Hour {
		t.Fatalf("daily=%+v %v", got, err)
	}
	gap, err := m.traffic(t.Context(), "hour", at("2026-03-08T05:25:00Z"), at("2026-03-08T09:00:00Z"), Scope{}, loc)
	if err != nil || len(gap.Points) != 1 || gap.Points[0].BytesIn != 0 {
		t.Fatalf("gap = %+v %v", gap, err)
	}
	if _, err := m.traffic(t.Context(), "hour", from, from.AddDate(1, 0, 5), Scope{}, loc); err == nil {
		t.Fatal("accepted oversized query")
	}
	if err := m.prune(t.Context(), now.AddDate(0, 0, 8)); err != nil {
		t.Fatal(err)
	}
	gap, err = m.traffic(t.Context(), "hour", from, to, Scope{}, loc)
	if err != nil || len(gap.Points) != 0 {
		t.Fatalf("hourly prune=%+v %v", gap, err)
	}
	got, err = m.traffic(t.Context(), "day", from, to, Scope{}, loc)
	if err != nil || len(got.Points) != 3 {
		t.Fatalf("premature daily prune=%+v %v", got, err)
	}
	if err := m.prune(t.Context(), now.AddDate(0, 0, 30)); err != nil {
		t.Fatal(err)
	}
	got, err = m.traffic(t.Context(), "day", from, to, Scope{}, loc)
	if err != nil || len(got.Points) != 0 {
		t.Fatalf("daily prune=%+v %v", got, err)
	}
}

func TestDayBoundariesFallAndSkippedMidnight(t *testing.T) {
	for _, tc := range []struct {
		zone, day, start string
		hours            time.Duration
	}{
		{"America/New_York", "2026-11-01", "2026-11-01T04:00:00Z", 25},
		{"America/Sao_Paulo", "2018-11-04", "2018-11-04T03:00:00Z", 23},
		{"Asia/Kathmandu", "2026-12-26", "2026-12-25T18:15:00Z", 24},
	} {
		loc, err := time.LoadLocation(tc.zone)
		if err != nil {
			t.Fatal(err)
		}
		next, err := time.Parse(time.DateOnly, tc.day)
		if err != nil {
			t.Fatal(err)
		}
		start, end := firstInstant(tc.day, loc), firstInstant(next.AddDate(0, 0, 1).Format(time.DateOnly), loc)
		if !start.Equal(at(tc.start)) || end.Sub(start) != tc.hours*time.Hour {
			t.Errorf("%s: start=%s length=%s", tc.zone, start, end.Sub(start))
		}
		lo, hi, err := bounds(dayBuckets, start.Add(time.Minute), end, loc)
		if err != nil || lo != tc.day || hi != next.AddDate(0, 0, 1).Format(time.DateOnly) {
			t.Errorf("%s: bounds=(%v,%v), err=%v", tc.zone, lo, hi, err)
		}
	}
}

func TestCounterRegressionStartsFreshBaseline(t *testing.T) {
	b := protocol.StatsBatch{Epoch: "p", ServerDay: "2026-11-02"}
	c := cursor{epoch: b.Epoch, day: b.ServerDay, present: true, in: 100, out: 50}
	if v := c.delta(b, protocol.ProxySample{TodayIn: 5, TodayOut: 70}); v != (Traffic{5, 70}) {
		t.Fatalf("reset delta = %+v", v)
	}
}

type settingsFunc func(context.Context) (settings.Settings, error)

func (get settingsFunc) Get(ctx context.Context) (settings.Settings, error) { return get(ctx) }

func TestLocationReflectsCurrentSettings(t *testing.T) {
	zone := "America/New_York"
	m := New(Deps{Settings: settingsFunc(func(context.Context) (settings.Settings, error) {
		return settings.Settings{Timezone: zone}, nil
	})})
	for _, want := range []string{"America/New_York", "Asia/Kathmandu"} {
		zone = want
		got, err := m.Location(t.Context())
		if err != nil || got.String() != want {
			t.Fatalf("Location = %v, %v; want %s", got, err, want)
		}
	}
	zone = "invalid-zone"
	if _, err := m.Location(t.Context()); err == nil {
		t.Fatal("invalid timezone did not return an error")
	}
}
