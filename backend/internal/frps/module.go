// Package frps 管理 frps 服务端的参数并渲染其配置。数据表：frps_servers、frps_allow_ports。
package frps

import (
	"context"
	"log/slog"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

type PortRange struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// Server 是其他模块做校验和渲染时需要的 frps 信息，端口为 0 表示未启用。
type Server struct {
	ID                string
	NodeID            string
	Name              string
	PublicHost        string
	BindPort          int
	KCPBindPort       int
	QUICBindPort      int
	VhostHTTPPort     int
	VhostHTTPSPort    int
	TCPMuxConnectPort int
	SubdomainHost     string
	AllowPorts        []PortRange // 为空表示不限制
}

type Service interface {
	Get(ctx context.Context, q store.Querier, id string) (Server, error)
	List(ctx context.Context) ([]Server, error)
	// AuthToken 返回明文，只供 frpc 渲染配置使用，不得写入日志或响应。
	AuthToken(ctx context.Context, q store.Querier, id string) (string, error)
}

type Deps struct {
	Log       *slog.Logger
	DB        *store.DB
	Secrets   *secret.Box
	Audit     auth.Auditor
	Nodes     node.Service
	Instances instance.Service
}

type Module struct{ Deps }

var (
	_ Service           = (*Module)(nil)
	_ instance.Renderer = (*Module)(nil)
)

func New(d Deps) *Module { return &Module{d} }

func (m *Module) Get(context.Context, store.Querier, string) (Server, error) {
	return Server{}, apierr.NotImplemented("frps.get")
}
func (m *Module) List(context.Context) ([]Server, error) {
	return nil, apierr.NotImplemented("frps.list")
}
func (m *Module) AuthToken(context.Context, store.Querier, string) (string, error) {
	return "", apierr.NotImplemented("frps.auth_token")
}
func (m *Module) Render(context.Context, store.Querier, string) (instance.Rendered, error) {
	return instance.Rendered{}, apierr.NotImplemented("frps.render")
}

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /frps", httpapi.Admin, httpapi.Todo("frps.list"))
	r.Handle("POST /frps", httpapi.Admin, httpapi.Todo("frps.create"))
	r.Handle("GET /frps/{id}", httpapi.Admin, httpapi.Todo("frps.get"))
	r.Handle("PATCH /frps/{id}", httpapi.Admin, httpapi.Todo("frps.update"))
	r.Handle("DELETE /frps/{id}", httpapi.Admin, httpapi.Todo("frps.delete"))
	r.Handle("POST /frps/{id}/rotate-token", httpapi.Admin, httpapi.Todo("frps.rotate_token"))
}
