// Package frps 管理 frps 服务端的参数并渲染其配置。数据表：frps_servers、frps_allow_ports。
package frps

import (
	"context"
	"log/slog"
	"slices"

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
	BindAddr          string
	ProxyBindAddr     string // TCP、UDP 隧道的实际监听地址，未单独设置时与 BindAddr 相同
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
	TLSForce          bool        // 只接受 TLS 连接，此时 wss 不可用
}

// ListenerAddresses 供 tunnel 以小接口取得监听地址，两个分支因此可以各自合并。
func (s Server) ListenerAddresses() (bindAddr, proxyBindAddr string) {
	return s.BindAddr, s.ProxyBindAddr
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
// 新建时同样调用，此时 proposed.ID 为空。
type TunnelChecker interface {
	CheckServerChange(ctx context.Context, q store.Querier, proposed Server) error
}

// ClientCount 是连接到一台 frps 的 frpc 与其隧道数量。
type ClientCount struct{ Clients, Tunnels int }

// Clients 由 frpc 模块实现，让 frps 能影响和查询连接到它的 frpc 而不反向依赖。
type Clients interface {
	// ClientIDs 返回连接到该 frps 的全部 frpc。
	ClientIDs(ctx context.Context, q store.Querier, frpsID string) ([]string, error)
	// CheckServerChange 在写事务内、写入新值之前调用；有 frpc 因此无法连接时返回 409 clients_affected。
	CheckServerChange(ctx context.Context, q store.Querier, proposed Server) error
	// CountByFrps 的键为 frps ID，没有的可省略。
	CountByFrps(ctx context.Context, q store.Querier) (map[string]ClientCount, error)
}

type Service interface {
	Get(ctx context.Context, q store.Querier, id string) (Server, error)
	List(ctx context.Context) ([]Server, error)
	// ListByNode 返回该节点上的全部 frps，含正在删除的：agent 确认移除前它们仍占用端口。可在事务中调用。
	ListByNode(ctx context.Context, q store.Querier, nodeID string) ([]Server, error)
	// AuthToken 返回明文，只供 frpc 渲染配置使用，不得写入日志或响应。
	AuthToken(ctx context.Context, q store.Querier, id string) (string, error)

	// 以下仅在启动阶段调用。
	RegisterTunnelChecker(c TunnelChecker)
	RegisterClients(c Clients)
}

type Deps struct {
	Log       *slog.Logger
	DB        *store.DB
	Secrets   *secret.Box
	Audit     auth.Auditor
	Nodes     node.TransactionalLookup
	Instances instance.Service
}

type Module struct {
	Deps
	tunnels TunnelChecker
	clients Clients
}

var (
	_ Service           = (*Module)(nil)
	_ instance.Renderer = (*Module)(nil)
)

func New(d Deps) *Module { return &Module{Deps: d} }

func (m *Module) RegisterTunnelChecker(c TunnelChecker) { m.tunnels = c }
func (m *Module) RegisterClients(c Clients)             { m.clients = c }

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /frps", httpapi.Admin, m.handleList)
	r.Handle("POST /frps", httpapi.Admin, m.handleCreate)
	r.Handle("GET /frps/{id}", httpapi.Admin, m.handleGet)
	r.Handle("PATCH /frps/{id}", httpapi.Admin, m.handleUpdate)
	r.Handle("DELETE /frps/{id}", httpapi.Admin, m.handleDelete)
	r.Handle("POST /frps/{id}/rotate-token", httpapi.Admin, m.handleRotateToken)
}
