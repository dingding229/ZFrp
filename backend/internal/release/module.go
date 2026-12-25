// Package release 维护 frp 官方版本与校验值，编排版本切换。数据表：frp_releases、frp_release_assets、upgrade_jobs、upgrade_job_items。
package release

import (
	"context"
	"log/slog"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/settings"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

type Deps struct {
	Log       *slog.Logger
	DB        *store.DB
	Bus       *events.Bus
	Audit     auth.Auditor
	Settings  settings.Service
	Instances instance.Service
	Gateway   node.Gateway // 订阅升级命令的 progress 与 result
}

type Module struct{ Deps }

var _ instance.AssetResolver = (*Module)(nil)

func New(d Deps) *Module { return &Module{d} }

func (m *Module) Resolve(context.Context, string, string, string) (protocol.Asset, error) {
	return protocol.Asset{}, apierr.NotImplemented("release.resolve")
}

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /frp-releases", httpapi.Admin, httpapi.Todo("release.list"))
	r.Handle("POST /frp-releases/refresh", httpapi.Admin, httpapi.Todo("release.refresh"))
	r.Handle("GET /upgrades", httpapi.Admin, httpapi.Todo("release.list_upgrades"))
	r.Handle("POST /upgrades", httpapi.Admin, httpapi.Todo("release.create_upgrade"))
	r.Handle("GET /upgrades/{id}", httpapi.Admin, httpapi.Todo("release.get_upgrade"))
}
