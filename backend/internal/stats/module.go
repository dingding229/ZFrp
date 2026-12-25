// Package stats 累计并查询流量。数据表：traffic_streams、traffic_cursors、traffic_hourly、traffic_daily。
package stats

import (
	"context"
	"log/slog"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/events"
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

type Deps struct {
	Log      *slog.Logger
	DB       *store.DB
	Bus      *events.Bus
	Settings settings.Service
	Tunnels  tunnel.Service
	Gateway  node.Gateway // 订阅 stats.batch
}

type Module struct{ Deps }

var _ Service = (*Module)(nil)

func New(d Deps) *Module { return &Module{d} }

func (m *Module) Total(context.Context, Scope, time.Time, time.Time) (Traffic, error) {
	return Traffic{}, apierr.NotImplemented("stats.total")
}

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /stats/traffic", httpapi.Admin, httpapi.Todo("stats.traffic"))
	r.Handle("GET /stats/top", httpapi.Admin, httpapi.Todo("stats.top"))
}
