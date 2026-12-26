// Package stats 累计并查询流量。数据表：traffic_streams、traffic_cursors、traffic_hourly、traffic_daily。
package stats

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/frps"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/settings"
	"github.com/dingding229/ZFrp/backend/internal/store"
	"github.com/dingding229/ZFrp/backend/internal/tunnel"
)

type Traffic struct {
	BytesIn  int64 `json:"bytes_in"`
	BytesOut int64 `json:"bytes_out"`
}

// Scope 限定统计范围，空字段表示不限。
type Scope struct{ FrpsID, NodeID, TunnelID string }

type Service interface {
	Total(ctx context.Context, s Scope, from, to time.Time) (Traffic, error)
}

// LocationService lets callers align their calendar windows with traffic buckets.
// It is separate from Service so existing total-only consumers stay compatible.
type LocationService interface {
	Location(ctx context.Context) (*time.Location, error)
}

// ConnectionGate is supplied by the node gateway. Use it synchronously in a
// registered handler with exactly its received ctx; it verifies current
// connection and credential, and keeps replacement out through commit. O1
// already holds the non-reentrant node lock and MUST NOT acquire it again.
type ConnectionGate interface {
	WithCurrentConnection(ctx context.Context, nodeID string, fn func() error) error
}

// EventRecorder is supplied by node for warnings visible on the panel.
type EventRecorder interface {
	RecordEvent(ctx context.Context, nodeID string, e protocol.Event) error
}

// MeasuredService is optional for consumers that need a nullable total.
type MeasuredService interface {
	TotalMeasured(ctx context.Context, s Scope, from, to time.Time) (total Traffic, measured bool, err error)
}

type Deps struct {
	Log         *slog.Logger
	DB          *store.DB
	Bus         *events.Bus
	Settings    settings.Service
	Tunnels     tunnel.Service
	Gateway     node.Gateway
	Connections ConnectionGate
	Warnings    EventRecorder
	Nodes       node.Service
	Servers     frps.Service
}

type Module struct {
	Deps
	warningMu   sync.Mutex
	warningAt   map[[2]string]time.Time
	unownedSeen map[node.Connection]map[string]struct{}
	pendingMu   sync.Mutex
	pending     map[node.Connection]*pendingHello
}

func (m *Module) readiness() error {
	if m.Connections == nil || m.Servers == nil || m.Settings == nil || m.Tunnels == nil || m.DB == nil {
		return apierr.NotImplemented("stats.dependencies")
	}
	return nil
}

var (
	_ Service         = (*Module)(nil)
	_ LocationService = (*Module)(nil)
	_ MeasuredService = (*Module)(nil)
)

func New(d Deps) *Module {
	if d.Connections == nil {
		d.Connections, _ = d.Gateway.(ConnectionGate)
	}
	if d.Warnings == nil {
		d.Warnings, _ = d.Gateway.(EventRecorder)
	}
	if d.Nodes == nil {
		d.Nodes, _ = d.Gateway.(node.Service)
	}
	m := &Module{Deps: d}
	if m.readiness() != nil && m.Log != nil {
		m.Log.Error("流量统计未接线", "connection_gate", d.Connections != nil, "frps", d.Servers != nil, "settings", d.Settings != nil, "tunnels", d.Tunnels != nil, "database", d.DB != nil)
	}
	if d.Gateway != nil {
		d.Gateway.OnConnect(node.Optional(m.handleConnect))
		d.Gateway.Handle(protocol.TypeStatsBatch, m.handleBatch)
	}
	return m
}

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /stats/traffic", httpapi.Admin, m.handleTraffic)
	r.Handle("GET /stats/top", httpapi.Admin, m.handleTop)
}
