// Package overview 汇总各模块数据供总览页使用。只读，没有数据表。
package overview

import (
	"log/slog"

	"github.com/dingding229/ZFrp/backend/internal/alert"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/stats"
	"github.com/dingding229/ZFrp/backend/internal/tunnel"
)

type Deps struct {
	Log       *slog.Logger
	Nodes     node.Service
	Instances instance.Service
	Tunnels   tunnel.Service
	Stats     stats.Service
	Alerts    alert.Service
}

type Module struct{ Deps }

func New(d Deps) *Module { return &Module{d} }

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /overview", httpapi.Admin, httpapi.Todo("overview.get"))
	r.Handle("GET /system/info", httpapi.Admin, httpapi.Todo("overview.system_info"))
}
