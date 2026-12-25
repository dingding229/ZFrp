package stats

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/collector"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/settings"
	"github.com/dingding229/ZFrp/backend/internal/store"
	"github.com/dingding229/ZFrp/backend/internal/tunnel"
)

func TestRebuiltQueueCanAnnounceBeforeFirstSample(t *testing.T) {
	m, _ := testModule(t, "UTC")
	now := time.Now().UTC()
	initial := protocol.StatsBatch{InstanceID: "s1", StreamID: "old", Sequence: 12, Epoch: "run", ServerDay: now.Format(time.DateOnly), SampledAt: now, Proxies: []protocol.ProxySample{{Name: "t1", TodayIn: 55}}}
	if err := m.ingest(t.Context(), "server", initial, now); err != nil {
		t.Fatal(err)
	}
	q, err := collector.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reports, bound, err := q.PrepareHello([]protocol.InstanceReport{{InstanceID: "s1", Kind: protocol.KindFRPS}})
	if err != nil || bound["s1"] == "" || bound["s1"] == "old" {
		t.Fatalf("rebuilt hello: %+v %v", reports, err)
	}
	if err := m.handleConnect(t.Context(), "server", protocol.Hello{Instances: reports}); err != nil {
		t.Fatal(err)
	}
	initial.Proxies[0].TodayIn = 90
	if err := q.Record(initial); err != nil {
		t.Fatal(err)
	}
	es, err := q.Ready(bound)
	if err != nil || len(es) != 1 {
		t.Fatalf("queue ready: %v %v", es, err)
	}
	if err := m.handleBatch(t.Context(), "server", es[0]); err != nil {
		t.Fatal(err)
	}
	if err := q.Confirm(es[0].ID); err != nil {
		t.Fatal(err)
	}
	got, err := m.Total(t.Context(), Scope{}, now.Add(-time.Second), now.Add(time.Second))
	if err != nil || got.BytesIn != 90 {
		t.Fatalf("same-day total %+v %v", got, err)
	}
}

func TestPermanentInvalidSamplesAckAndTemporaryFailureDoesNot(t *testing.T) {
	m, _ := testModule(t, "UTC")
	now := time.Now().UTC()
	var warnings []protocol.Event
	m.Warnings = warningFunc(func(_ string, e protocol.Event) { warnings = append(warnings, e) })
	b := protocol.StatsBatch{InstanceID: "s1", StreamID: "s", Epoch: "p", Sequence: 1, SampledAt: now, ServerDay: now.Format(time.DateOnly), Proxies: []protocol.ProxySample{{Name: "t1", TodayIn: maxProxyDay + 1}}}
	send := func(v protocol.StatsBatch) error {
		e, err := protocol.NewEnvelope("batch", protocol.TypeStatsBatch, "", v)
		if err != nil {
			return err
		}
		return m.handleBatch(t.Context(), "server", e)
	}
	if err := m.handleBatch(t.Context(), "server", protocol.Envelope{Payload: json.RawMessage(`{`)}); err != nil {
		t.Fatalf("bad JSON blocked ACK: %v", err)
	}
	for range 3 {
		if err := send(b); err != nil {
			t.Fatalf("oversize batch blocked ACK: %v", err)
		}
	}
	b.Proxies[0].TodayIn = 3
	b.InstanceID = "removed"
	if err := send(b); err != nil {
		t.Fatalf("deleted frps blocked ACK: %v", err)
	}
	if len(warnings) != 2 || warnings[0].Type != "stats.invalid_batch" || warnings[1].Type != "stats.unowned_batch" {
		t.Fatalf("warnings were not rate limited: %+v", warnings)
	}
	if v, ok, err := m.TotalMeasured(t.Context(), Scope{}, now.Add(-time.Second), now.Add(time.Second)); err != nil || ok || v != (Traffic{}) {
		t.Fatalf("permanent invalid sample persisted %+v %v %v", v, ok, err)
	}
	b.InstanceID = "s1"
	m.Settings = settingsFunc(func(context.Context) (settings.Settings, error) { return settings.Settings{}, fmt.Errorf("transient") })
	if err := send(b); err == nil {
		t.Fatal("settings error was acknowledged")
	}
}

type statsAdmin struct{}

func (statsAdmin) AuthenticateAdmin(*http.Request) (httpapi.Principal, error) {
	return httpapi.Principal{}, nil
}
func (statsAdmin) AuthenticateAgent(*http.Request) (httpapi.Principal, error) {
	return httpapi.Principal{}, nil
}

type namesNodes struct{ node.Service }

func (namesNodes) Get(_ context.Context, id string) (node.Node, error) {
	return node.Node{ID: id, Name: "name-" + id}, nil
}

func statsHTTP(t *testing.T, m *Module) http.Handler {
	t.Helper()
	h, err := httpapi.New(httpapi.Options{Log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), AdminAuth: statsAdmin{}, AgentAuth: statsAdmin{}, Ready: func(context.Context) error { return nil }, Modules: []httpapi.Module{m}})
	if err != nil {
		t.Fatal(err)
	}
	return h
}
func callStats(t *testing.T, h http.Handler, path string, status int) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, httpapi.Prefix+path, nil))
	if w.Code != status {
		t.Fatalf("%s status %d wanted %d: %s", path, w.Code, status, w.Body.String())
	}
	return w
}

func TestMissingDependenciesYield501WithoutBreakingHello(t *testing.T) {
	seed, _ := testModule(t, "UTC")
	for _, missing := range []func(*Deps){func(d *Deps) { d.Servers = nil }, func(d *Deps) { d.Connections = nil }} {
		var logs bytes.Buffer
		d := seed.Deps
		d.Log = slog.New(slog.NewTextHandler(&logs, nil))
		g := &testGateway{}
		d.Gateway = g
		missing(&d)
		m := New(d)
		h := statsHTTP(t, m)
		callStats(t, h, "/stats/traffic", 501)
		callStats(t, h, "/stats/top", 501)
		now := time.Now()
		if _, err := m.Total(t.Context(), Scope{}, now.Add(-time.Hour), now); apierr.From(err).Status != 501 {
			t.Fatalf("Total error=%v", err)
		}
		if err := g.hello(t.Context(), "server", protocol.Hello{Instances: []protocol.InstanceReport{report("s1", "stream")}}); err != nil {
			t.Fatal(err)
		}
		if strings.Count(logs.String(), "level=ERROR") != 2 {
			t.Fatalf("startup and handshake should record errors: %s", logs.String())
		}
	}
}

func TestOverflowDoesNotPoisonBucketsOrQueries(t *testing.T) {
	m, ts := testModule(t, "UTC")
	now := time.Now().UTC()
	ts["other"] = tunnel.Ref{ID: "other", FrpsID: "s1", NodeID: "another", Name: "other"}
	b := protocol.StatsBatch{InstanceID: "s1", StreamID: "stream", Sequence: 1, Epoch: "run1", SampledAt: now, ServerDay: now.Format(time.DateOnly), Proxies: []protocol.ProxySample{{Name: "t1", TodayIn: maxProxyDay}}}
	if err := m.ingest(t.Context(), "server", b, now); err != nil {
		t.Fatal(err)
	}
	b.Sequence++
	b.Epoch = "run2"
	b.Proxies = []protocol.ProxySample{{Name: "t1", TodayIn: 10}, {Name: "other", TodayOut: 17}}
	if err := m.ingest(t.Context(), "server", b, now); err != nil {
		t.Fatal(err)
	}
	want := Traffic{maxProxyDay, 17}
	got, err := m.Total(t.Context(), Scope{}, now.Add(-time.Second), now.Add(time.Second))
	if err != nil || got != want {
		t.Fatalf("over-budget delta poisoned another proxy: %+v %v", got, err)
	}
	hAt := store.Millis(hour(now))
	sqlOK(t, m, fmt.Sprintf(`UPDATE traffic_hourly SET bytes_in=%d WHERE bucket_at=%d AND tunnel_id='t1'`, int64(math.MaxInt64), hAt))
	sqlOK(t, m, fmt.Sprintf(`UPDATE traffic_hourly SET bytes_in=123 WHERE bucket_at=%d AND tunnel_id='other'`, hAt))
	from, to := now.Add(-time.Second), now.Add(time.Second)
	want = Traffic{math.MaxInt64, 17}
	got, err = m.Total(t.Context(), Scope{}, from, to)
	if err != nil || got != want {
		t.Fatalf("overflow total %+v %v", got, err)
	}
	s, err := m.traffic(t.Context(), "hour", from, to, Scope{}, time.UTC)
	if err != nil || len(s.Points) != 1 || s.Total != want || s.Points[0].Traffic != want {
		t.Fatalf("overflow series %+v %v", s, err)
	}
	top, err := m.topWithTable(t.Context(), "frps", 10, from, to, time.UTC, hourBuckets)
	if err != nil || len(top) != 1 || top[0].Traffic != want {
		t.Fatalf("overflow top %+v %v", top, err)
	}
	h := statsHTTP(t, m)
	q := url.Values{"from": {from.Format(time.RFC3339Nano)}, "to": {to.Format(time.RFC3339Nano)}}
	for _, path := range []string{"/stats/traffic?", "/stats/top?by=frps&"} {
		w := callStats(t, h, path+q.Encode(), 200)
		var v struct {
			Saturated bool `json:"saturated"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || !v.Saturated || w.Header().Get("X-Stats-Saturated") != "" {
			t.Fatalf("missing JSON saturation: %s (%v)", w.Body.String(), err)
		}
	}
}

func TestQueryHTTPFallbackDefaultsAndDimensions(t *testing.T) {
	m, ts := testModule(t, "UTC")
	m.Nodes = namesNodes{}
	ts["other"] = tunnel.Ref{ID: "other", FrpsID: "s1", NodeID: "another", Name: "other"}
	now := time.Now().UTC()
	old := now.AddDate(0, 0, -12).Truncate(time.Hour).Add(30 * time.Minute)
	fresh := now.Add(-time.Hour)
	for i, when := range []time.Time{old, fresh} {
		b := protocol.StatsBatch{InstanceID: "s1", StreamID: "stream", Sequence: int64(i + 1), Epoch: "run", SampledAt: when, ServerDay: when.Format(time.DateOnly), Proxies: []protocol.ProxySample{{Name: "t1", TodayIn: 19}, {Name: "other", TodayOut: 23}}}
		if err := m.ingest(t.Context(), "server", b, now); err != nil {
			t.Fatal(err)
		}
	}
	from, to := old.Add(time.Minute), now.Add(time.Minute)
	expected := Traffic{38, 46}
	got, ok, r, err := m.TotalWithRange(t.Context(), Scope{}, from, to)
	if err != nil || !ok || got != expected || r.Granularity != "day" {
		t.Fatalf("fallback %+v %v %+v %v", got, ok, r, err)
	}
	h := statsHTTP(t, m)
	q := url.Values{"from": {from.Format(time.RFC3339)}, "to": {to.Format(time.RFC3339)}}
	checkRange := func(w *httptest.ResponseRecorder, field string, expected Range) {
		t.Helper()
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		var bucket string
		var from, to time.Time
		if json.Unmarshal(payload[field], &bucket) != nil || json.Unmarshal(payload["effective_from"], &from) != nil || json.Unmarshal(payload["effective_to"], &to) != nil || bucket != expected.Granularity || !from.Equal(expected.From) || !to.Equal(expected.To) {
			t.Fatalf("wrong effective range: %s", w.Body.String())
		}
		if field == "granularity" && payload["effective_bucket"] != nil {
			t.Fatal("duplicate granularity on curve")
		}
		for name := range w.Header() {
			if strings.HasPrefix(name, "X-Stats-") {
				t.Fatalf("unexpected stats header %s", name)
			}
		}
	}
	w := callStats(t, h, "/stats/traffic?"+q.Encode(), 200)
	checkRange(w, "granularity", r)
	var s series
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil || s.Granularity != "day" || s.Total != expected || len(s.Points) != 2 {
		t.Fatalf("fallback series %+v %v", s, err)
	}
	for _, by := range []string{"tunnel", "node", "frps"} {
		w := callStats(t, h, "/stats/top?by="+by+"&"+q.Encode(), 200)
		checkRange(w, "effective_bucket", r)
		var v topResponse
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		var sum Traffic
		for _, i := range v.Items {
			sum.add(i.Traffic)
			if i.Deleted || i.Name == "" {
				t.Errorf("%s name missing: %+v", by, i)
			}
		}
		if sum != expected {
			t.Errorf("%s summed %+v, want %+v", by, sum, expected)
		}
	}
	for _, path := range []string{"/stats/traffic?granularity=minute", "/stats/traffic?from=yesterday", "/stats/top?by=foo", "/stats/top?limit=51", "/stats/top?limit=0", "/stats/top?to="} {
		callStats(t, h, path, 400)
	}
	w = callStats(t, h, "/stats/traffic", 200)
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil || s.Granularity != "hour" || s.EffectiveFrom.IsZero() || s.EffectiveTo.IsZero() {
		t.Fatalf("wrong default range: %s (%v)", w.Body.String(), err)
	}
	empty := callStats(t, h, "/stats/traffic?tunnel_id=not-sampled&"+q.Encode(), 200)
	checkRange(empty, "granularity", r)
	if err := json.Unmarshal(empty.Body.Bytes(), &s); err != nil || s.Points == nil || len(s.Points) != 0 {
		t.Fatalf("empty series: %s (%v)", empty.Body.String(), err)
	}
	w = callStats(t, h, "/stats/top", 200)
	if !strings.Contains(w.Body.String(), `"id":"t1"`) {
		t.Fatalf("wrong default ranking: %s", w.Body.String())
	}
	loc, _ := time.LoadLocation("America/New_York")
	fixed := at("2026-11-02T21:09:00Z")
	a, b, err := queryRange(nil, "day", fixed, loc)
	if err != nil || !a.Equal(at("2026-10-27T04:00:00Z")) || !b.Equal(fixed) {
		t.Fatalf("default days: %s–%s %v", a, b, err)
	}
}

func TestChangingTimezoneFutureClampAndExpiredSampleWarning(t *testing.T) {
	m, _ := testModule(t, "UTC")
	now := at("2026-11-02T20:00:00Z")
	zone := "UTC"
	m.Settings = settingsFunc(func(context.Context) (settings.Settings, error) {
		return settings.Settings{Timezone: zone, HourlyStatsDays: 1, DailyStatsDays: 2}, nil
	})
	var warnings []protocol.Event
	m.Warnings = warningFunc(func(_ string, e protocol.Event) { warnings = append(warnings, e) })
	b := protocol.StatsBatch{InstanceID: "s1", StreamID: "stream", Epoch: "p", ServerDay: "2026-11-02", SampledAt: now.AddDate(0, 0, -3), Sequence: 1, Proxies: []protocol.ProxySample{{Name: "t1", TodayIn: 3}}}
	send := func() {
		t.Helper()
		if err := m.ingest(t.Context(), "server", b, now); err != nil {
			t.Fatal(err)
		}
	}
	send()
	b.Sequence++
	b.SampledAt = now
	b.Proxies[0].TodayIn = 5
	send()
	zone = "Asia/Kathmandu"
	b.Sequence++
	b.SampledAt = now.Add(25 * time.Hour)
	b.Proxies[0].TodayIn = 12
	send()
	b.Sequence = 2
	b.SampledAt = now.Add(5 * time.Minute)
	send() // older sequence with newer sampled_at, diagnostic only
	loc, _ := m.Location(t.Context())
	s, err := m.traffic(t.Context(), "day", now.AddDate(0, 0, -1), now.AddDate(0, 0, 2), Scope{}, loc)
	if err != nil || len(s.Points) != 2 || s.Points[0].BytesIn != 2 || s.Points[1].BytesIn != 7 || len(warnings) != 2 || warnings[0].Type != "stats.expired_batch" || warnings[1].Type != "stats.sequence_rollback" {
		t.Fatalf("timezone/clock behavior: %+v warnings=%+v err=%v", s, warnings, err)
	}
}

func TestRetentionCommitsEachBoundedBatch(t *testing.T) {
	m, _ := testModule(t, "UTC")
	sqlOK(t, m, fmt.Sprintf(`WITH RECURSIVE ids(n) AS (VALUES (1) UNION ALL SELECT n+1 FROM ids WHERE n<%d)
 INSERT INTO traffic_hourly(bucket_at,frps_id,node_id,tunnel_id) SELECT 0,'s1','client',printf('tun_%%05d',n) FROM ids`, pruneBatchSize+2))
	sqlOK(t, m, fmt.Sprintf(`CREATE TRIGGER last_batch BEFORE DELETE ON traffic_hourly WHEN OLD.tunnel_id='tun_%05d' BEGIN SELECT RAISE(ABORT,'interrupted'); END`, pruneBatchSize+1))
	if err := m.prune(t.Context(), time.Now()); err == nil {
		t.Fatal("expected second-batch failure")
	}
	count := func(want int) {
		t.Helper()
		var n int
		if err := m.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM traffic_hourly`).Scan(&n); err != nil || n != want {
			t.Fatalf("remaining=%d want=%d err=%v", n, want, err)
		}
	}
	count(2)
	sqlOK(t, m, `DROP TRIGGER last_batch`)
	if err := m.prune(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	count(0)
}
