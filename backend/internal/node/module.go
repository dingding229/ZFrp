// Package node 管理节点、注册码、凭证，以及与 agent 的连接。数据表：nodes、node_credentials、enrollments、node_commands、node_events。
package node

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/settings"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

type Node struct {
	ID           string
	Name         string
	Role         string // frps、frpc、hybrid
	OS           string
	Arch         string
	AgentVersion string
	Capabilities []string
	Online       bool
	LastSeenAt   *time.Time
}

type Service interface {
	Get(ctx context.Context, id string) (Node, error)
	List(ctx context.Context) ([]Node, error)
}

type (
	// MessageHandler 处理 agent 主动上报的消息；返回 nil 后网关才会对需要确认的消息回 ack。
	MessageHandler func(ctx context.Context, nodeID string, e protocol.Envelope) error
	// ConnectHandler 在握手完成后调用，用于按上报的实际状态对账。
	ConnectHandler func(ctx context.Context, nodeID string, h protocol.Hello) error
)

// Gateway 是其他模块与 agent 通信的唯一入口。
type Gateway interface {
	Online(nodeID string) bool
	// Enqueue 持久化命令并在提交后发送；离线时保留到重连。返回命令 ID。
	// 结果以 TypeResult 或 TypeProgress 交给 Handle 注册的处理函数。
	Enqueue(ctx context.Context, q store.Querier, nodeID string, t protocol.Type, payload any) (string, error)
	// Call 发送一次性命令并等待结果，不落库；离线时立即返回错误。用于查日志等只读操作。
	Call(ctx context.Context, nodeID string, t protocol.Type, payload any) (protocol.Envelope, error)
	// Handle、OnConnect 只能在启动阶段调用；同一类型可注册多个处理函数。
	Handle(t protocol.Type, h MessageHandler)
	OnConnect(h ConnectHandler)
}

type Deps struct {
	Log      *slog.Logger
	DB       *store.DB
	Secrets  *secret.Box
	Bus      *events.Bus
	Audit    auth.Auditor
	Settings settings.Service
}

type Module struct{ Deps }

var (
	_ Service                    = (*Module)(nil)
	_ Gateway                    = (*Module)(nil)
	_ httpapi.AgentAuthenticator = (*Module)(nil)
)

func New(d Deps) *Module { return &Module{d} }

func (m *Module) AuthenticateAgent(*http.Request) (httpapi.Principal, error) {
	return httpapi.Principal{}, apierr.NotImplemented("node.agent_auth")
}
func (m *Module) Get(context.Context, string) (Node, error) {
	return Node{}, apierr.NotImplemented("node.get")
}
func (m *Module) List(context.Context) ([]Node, error) {
	return nil, apierr.NotImplemented("node.list")
}
func (m *Module) Online(string) bool { return false }
func (m *Module) Enqueue(context.Context, store.Querier, string, protocol.Type, any) (string, error) {
	return "", apierr.NotImplemented("node.enqueue")
}
func (m *Module) Call(context.Context, string, protocol.Type, any) (protocol.Envelope, error) {
	return protocol.Envelope{}, apierr.NotImplemented("node.call")
}
func (m *Module) Handle(protocol.Type, MessageHandler) {}
func (m *Module) OnConnect(ConnectHandler)             {}

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /nodes", httpapi.Admin, httpapi.Todo("node.list"))
	r.Handle("GET /nodes/{id}", httpapi.Admin, httpapi.Todo("node.get"))
	r.Handle("PATCH /nodes/{id}", httpapi.Admin, httpapi.Todo("node.update"))
	r.Handle("DELETE /nodes/{id}", httpapi.Admin, httpapi.Todo("node.delete"))
	r.Handle("POST /nodes/{id}/credential/revoke", httpapi.Admin, httpapi.Todo("node.revoke_credential"))
	r.Handle("POST /nodes/{id}/credential/rotate", httpapi.Admin, httpapi.Todo("node.rotate_credential"))
	r.Handle("GET /enrollments", httpapi.Admin, httpapi.Todo("node.list_enrollments"))
	r.Handle("POST /enrollments", httpapi.Admin, httpapi.Todo("node.create_enrollment"))
	r.Handle("DELETE /enrollments/{id}", httpapi.Admin, httpapi.Todo("node.delete_enrollment"))
	r.Handle("GET /events", httpapi.Admin, httpapi.Todo("node.list_events"))

	r.Handle("POST /agent/enroll", httpapi.Public, httpapi.Todo("node.agent_enroll"))
	r.Handle("GET /agent/ws", httpapi.Agent, httpapi.Todo("node.agent_connect"))
	r.Handle("GET /agent/install.sh", httpapi.Public, httpapi.Todo("node.agent_install_script"))
	r.Handle("GET /agent/download/{os}/{arch}", httpapi.Public, httpapi.Todo("node.agent_download"))
}
