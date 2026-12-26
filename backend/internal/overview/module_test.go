package overview

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/stats"
	"github.com/dingding229/ZFrp/backend/internal/tunnel"
	"github.com/dingding229/ZFrp/backend/internal/version"
)

type nodes struct{ node.Service }

func (nodes) List(context.Context) ([]node.Node, error) {
	return []node.Node{{ID: "live", Online: true}, {ID: "offline"}}, nil
}

type instances struct{ instance.Service }

func (instances) List(context.Context) ([]instance.Instance, error) {
	return []instance.Instance{
		{NodeID: "live", Kind: protocol.KindFRPS, ActualState: "running"},
		{NodeID: "offline", Kind: protocol.KindFRPS, ActualState: "running"},
		{NodeID: "live", Kind: protocol.KindFRPC, ActualState: "failed"},
	}, nil
}

type tunnels struct{ tunnel.Service }

func (tunnels) List(context.Context) ([]tunnel.Ref, error) {
	return []tunnel.Ref{
		{Enabled: true, RuntimeStatus: "running"}, {Enabled: true, RuntimeStatus: "error"}, {Enabled: false, RuntimeStatus: "running"},
	}, nil
}

type timezone struct{ loc *time.Location }

func (z timezone) Location(context.Context) (*time.Location, error) { return z.loc, nil }

type alerts int

func (a alerts) FiringCount(context.Context) (int, error) { return int(a), nil }

type schema int

func (s schema) SchemaVersion(context.Context) (int, error) { return int(s), nil }

type traffic func(context.Context, stats.Scope, time.Time, time.Time) (stats.Traffic, error)

func (s traffic) Total(ctx context.Context, scope stats.Scope, from, to time.Time) (stats.Traffic, error) {
	return s(ctx, scope, from, to)
}

func TestOverviewCountsAndCivilDay(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 3, 8, 12, 0, 0, 0, time.UTC)
	m := New(Deps{Nodes: nodes{}, Instances: instances{}, Tunnels: tunnels{}, Alerts: alerts(2), Location: timezone{loc},
		Events: func(_ context.Context, n int) ([]Event, error) {
			if n != 10 {
				t.Fatalf("wants %d recent events", n)
			}
			return []Event{{ID: "last"}}, nil
		},
		Stats: traffic(func(_ context.Context, scope stats.Scope, from, to time.Time) (stats.Traffic, error) {
			if scope != (stats.Scope{}) || !from.Equal(time.Date(2026, 3, 8, 5, 0, 0, 0, time.UTC)) || to.Sub(from) != 23*time.Hour {
				t.Fatalf("wrong civil day: %v %v", from, to)
			}
			return stats.Traffic{BytesIn: 33, BytesOut: 44}, nil
		}),
	})
	out, err := m.read(t.Context(), now)
	if err != nil {
		t.Fatal(err)
	}
	if out.Nodes != (nodeCounts{Total: 2, Online: 1}) || out.Frps != (instanceCounts{Total: 2, Running: 1}) || out.Frpc != (instanceCounts{Total: 1, Failed: 1}) || out.Tunnels != (tunnelCounts{Total: 3, Enabled: 2, Running: 1, Error: 1}) || out.FiringAlerts != 2 || out.TrafficToday.BytesIn != 33 || out.TrafficToday.BytesOut != 44 || len(out.RecentEvents) != 1 || out.RecentEvents[0].ID != "last" {
		t.Fatalf("unexpected snapshot: %+v", out)
	}
	m.Stats = traffic(func(context.Context, stats.Scope, time.Time, time.Time) (stats.Traffic, error) {
		return stats.Traffic{}, apierr.NotImplemented("stats.total")
	})
	w := httptest.NewRecorder()
	err = m.overview(w, httptest.NewRequest(http.MethodGet, "/overview", nil))
	if err == nil || apierr.From(err).Status != 501 || w.Body.Len() != 0 {
		t.Fatalf("expected 501 without fabricated metrics: %v %q", err, w.Body.String())
	}
}

func TestSystemInfoUsesActualAppMetadata(t *testing.T) {
	started := time.Date(2026, 12, 25, 11, 1, 2, 0, time.FixedZone("test", 3600))
	m := New(Deps{Schema: schema(220), StartedAt: started})
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/system/info", nil)
	if err := m.systemInfo(w, req); err != nil {
		t.Fatal(err)
	}
	var out systemView
	if err := json.NewDecoder(w.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if w.Code != 200 || out.SchemaVersion != 220 || !out.StartedAt.Equal(started) || out.StartedAt.Location() != time.UTC || out.FrpBaselineVersion != version.BaselineFRP || out.Version != version.Version || out.Commit != version.Commit || out.AgentProtocol != (protocolRange{Min: protocol.MinVersion, Max: protocol.MaxVersion}) {
		t.Fatalf("unexpected metadata: %+v", out)
	}
	m.StartedAt = time.Time{}
	if err := m.systemInfo(httptest.NewRecorder(), req); err == nil || apierr.From(err).Status != 501 {
		t.Fatalf("expected unavailable metadata, got %v", err)
	}
}
