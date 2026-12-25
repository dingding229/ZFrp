// Package frps 管理 frps 服务端的参数并渲染其配置。数据表：frps_servers、frps_allow_ports。
package frps

import (
	"context"
	"log/slog"
	"slices"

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
	UDPPacketSize     int         // 0 表示 frp 默认值；frpc 必须一致
	TCPMux            *bool       // nil 表示 frp 默认值；frpc 必须一致
}

// ReservedPort 是 frps 自身监听的端口。
type ReservedPort struct {
	Protocol string // tcp 或 udp
	Port     int
	Name     string // 对应的字段名，如 bind_port
}

// ReservedPorts 返回已启用的自身端口。frp 允许 vhost 端口与 bind_port 相同，此时各列一项。
// 不含 agent 本地管理端口：它由 agent 每次启动时在 127.0.0.1 上随机选取，面板不知道其值。
func (s Server) ReservedPorts() []ReservedPort {
	all := []ReservedPort{
		{"tcp", s.BindPort, "bind_port"},
		{"udp", s.KCPBindPort, "kcp_bind_port"},
		{"udp", s.QUICBindPort, "quic_bind_port"},
		{"tcp", s.VhostHTTPPort, "vhost_http_port"},
		{"tcp", s.VhostHTTPSPort, "vhost_https_port"},
		{"tcp", s.TCPMuxConnectPort, "tcpmux_connect_port"},
	}
	return slices.DeleteFunc(all, func(p ReservedPort) bool { return p.Port == 0 })
}

// TunnelChecker 由 tunnel 模块实现，检查 frps 改动是否会使现有隧道失效。
// 在 frps 的写事务内、写入新值之前调用；返回的错误（409 tunnels_affected）原样交给前端。
type TunnelChecker interface {
	CheckServerChange(ctx context.Context, q store.Querier, proposed Server) error
}

type Service interface {
	Get(ctx context.Context, q store.Querier, id string) (Server, error)
	List(ctx context.Context) ([]Server, error)
	// AuthToken 返回明文，只供 frpc 渲染配置使用，不得写入日志或响应。
	AuthToken(ctx context.Context, q store.Querier, id string) (string, error)

	// 以下仅在启动阶段调用。
	RegisterTunnelChecker(c TunnelChecker)
}

type Deps struct {
	Log       *slog.Logger
	DB        *store.DB
	Secrets   *secret.Box
	Audit     auth.Auditor
	Nodes     node.Service
	Instances instance.Service
}

type Module struct {
	Deps
	tunnels TunnelChecker
}

var (
	_ Service           = (*Module)(nil)
	_ instance.Renderer = (*Module)(nil)
)

func New(d Deps) *Module { return &Module{Deps: d} }

func (m *Module) RegisterTunnelChecker(c TunnelChecker) { m.tunnels = c }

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
