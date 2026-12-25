// Package stats 累计并查询流量。数据表：traffic_streams、traffic_cursors、traffic_hourly、traffic_daily。
package stats

import (
	"context"
	"log/slog"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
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

// StreamGate holds the authenticated connection and handshake's stream binding
// current for fn's entire lifetime (including commit). It must also check that
// the reporting node owns the specified frps instance. A stale connection or
// unexpected stream must return an error without calling fn.
type StreamGate interface {
	WithStream(ctx context.Context, nodeID, instanceID, streamID string, fn func() error) error
}

// MeasuredService is optional for consumers that need a nullable total.
type MeasuredService interface {
	TotalMeasured(ctx context.Context, s Scope, from, to time.Time) (total Traffic, measured bool, err error)
}

type Deps struct {
	Log      *slog.Logger
	DB       *store.DB
	Bus      *events.Bus
	Settings settings.Service
	Tunnels  tunnel.Service
	Gateway  node.Gateway
	Streams  StreamGate
	Nodes    node.Service
	Servers  frps.Service
}

type Module struct{ Deps }

var (
	_ Service         = (*Module)(nil)
	_ MeasuredService = (*Module)(nil)
)

func New(d Deps) *Module {
	if d.Streams == nil {
		d.Streams, _ = d.Gateway.(StreamGate)
	}
	if d.Nodes == nil {
		d.Nodes, _ = d.Gateway.(node.Service)
	}
	m := &Module{d}
	if d.Gateway != nil {
		d.Gateway.Handle(protocol.TypeStatsBatch, m.handleBatch)
	}
	return m
}

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /stats/traffic", httpapi.Admin, m.handleTraffic)
	r.Handle("GET /stats/top", httpapi.Admin, m.handleTop)
}
