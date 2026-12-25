// Package tunnel 管理隧道与访问端，并检查端口、域名冲突。数据表：tunnels、tunnel_domains、visitors。
package tunnel

import (
	"context"
	"log/slog"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/frpc"
	"github.com/dingding229/ZFrp/backend/internal/frps"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

// Ref 是统计、告警等模块需要的隧道概要。隧道 ID 同时是 frp 中的代理名。
type Ref struct {
	ID            string
	Name          string
	Type          string
	Enabled       bool
	FrpcID        string
	FrpsID        string
	NodeID        string
	RuntimeStatus string
}

type Service interface {
	Lookup(ctx context.Context, ids []string) (map[string]Ref, error)
	List(ctx context.Context) ([]Ref, error)
}

type Deps struct {
	Log       *slog.Logger
	DB        *store.DB
	Secrets   *secret.Box
	Bus       *events.Bus
	Audit     auth.Auditor
	Servers   frps.Service
	Clients   frpc.Service
	Instances instance.Service
	Gateway   node.Gateway // 订阅 instance.status 更新隧道运行状态
}

type Module struct{ Deps }

var (
	_ Service          = (*Module)(nil)
	_ frpc.ProxySource = (*Module)(nil)
)

func New(d Deps) *Module { return &Module{d} }

func (m *Module) Lookup(context.Context, []string) (map[string]Ref, error) {
	return nil, apierr.NotImplemented("tunnel.lookup")
}
func (m *Module) List(context.Context) ([]Ref, error) {
	return nil, apierr.NotImplemented("tunnel.list")
}
func (m *Module) ProxiesFor(context.Context, store.Querier, string) (frpc.Proxies, error) {
	return frpc.Proxies{}, apierr.NotImplemented("tunnel.proxies")
}

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /tunnels", httpapi.Admin, httpapi.Todo("tunnel.list"))
	r.Handle("POST /tunnels", httpapi.Admin, httpapi.Todo("tunnel.create"))
	r.Handle("POST /tunnels/check", httpapi.Admin, httpapi.Todo("tunnel.check"))
	r.Handle("POST /tunnels/batch", httpapi.Admin, httpapi.Todo("tunnel.batch"))
	r.Handle("GET /tunnels/{id}", httpapi.Admin, httpapi.Todo("tunnel.get"))
	r.Handle("PATCH /tunnels/{id}", httpapi.Admin, httpapi.Todo("tunnel.update"))
	r.Handle("DELETE /tunnels/{id}", httpapi.Admin, httpapi.Todo("tunnel.delete"))
	r.Handle("GET /visitors", httpapi.Admin, httpapi.Todo("visitor.list"))
	r.Handle("POST /visitors", httpapi.Admin, httpapi.Todo("visitor.create"))
	r.Handle("GET /visitors/{id}", httpapi.Admin, httpapi.Todo("visitor.get"))
	r.Handle("PATCH /visitors/{id}", httpapi.Admin, httpapi.Todo("visitor.update"))
	r.Handle("DELETE /visitors/{id}", httpapi.Admin, httpapi.Todo("visitor.delete"))
}
