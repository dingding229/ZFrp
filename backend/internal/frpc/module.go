// Package frpc 管理设备上的 frpc（每台设备对每台 frps 一个）并渲染其配置。数据表：frpc_clients。
package frpc

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/frps"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

type Client struct {
	ID     string
	NodeID string
	FrpsID string
	Name   string
}

type Service interface {
	Get(ctx context.Context, q store.Querier, id string) (Client, error)
	List(ctx context.Context) ([]Client, error)
	// RegisterProxies 仅在启动阶段调用。
	RegisterProxies(s ProxySource)
}

// Proxies 是写入 frpc 配置 proxies 与 visitors 数组的内容，每项为完整的 frp JSON 对象，只含已启用的。
type Proxies struct {
	Proxies  []json.RawMessage
	Visitors []json.RawMessage
}

// ProxySource 由 tunnel 模块实现。
type ProxySource interface {
	ProxiesFor(ctx context.Context, q store.Querier, frpcID string) (Proxies, error)
}

// TunnelCount 是一个 frpc 上的隧道与访问端数量，含已停用的。
type TunnelCount struct{ Tunnels, Visitors int }

// TunnelCounter 可由 ProxySource 的实现者一并实现，RegisterProxies 时自动识别。键为 frpc ID，没有的可省略。
type TunnelCounter interface {
	CountByFrpc(ctx context.Context, q store.Querier) (map[string]TunnelCount, error)
}

type Deps struct {
	Log       *slog.Logger
	DB        *store.DB
	Audit     auth.Auditor
	Nodes     node.Service
	Instances instance.Service
	Servers   frps.Service
}

type Module struct{ Deps }

var (
	_ Service           = (*Module)(nil)
	_ instance.Renderer = (*Module)(nil)
)

func New(d Deps) *Module { return &Module{d} }

func (m *Module) Get(context.Context, store.Querier, string) (Client, error) {
	return Client{}, apierr.NotImplemented("frpc.get")
}
func (m *Module) List(context.Context) ([]Client, error) {
	return nil, apierr.NotImplemented("frpc.list")
}
func (m *Module) RegisterProxies(ProxySource) {}
func (m *Module) Render(context.Context, store.Querier, string) (instance.Rendered, error) {
	return instance.Rendered{}, apierr.NotImplemented("frpc.render")
}

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /frpc", httpapi.Admin, httpapi.Todo("frpc.list"))
	r.Handle("POST /frpc", httpapi.Admin, httpapi.Todo("frpc.create"))
	r.Handle("GET /frpc/{id}", httpapi.Admin, httpapi.Todo("frpc.get"))
	r.Handle("PATCH /frpc/{id}", httpapi.Admin, httpapi.Todo("frpc.update"))
	r.Handle("DELETE /frpc/{id}", httpapi.Admin, httpapi.Todo("frpc.delete"))
}
