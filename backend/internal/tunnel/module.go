// Package tunnel 管理隧道与访问端，并检查端口、域名冲突。数据表：tunnels、tunnel_domains、visitors。
package tunnel

import (
	"context"
	"log/slog"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/frpc"
	"github.com/dingding229/ZFrp/backend/internal/frps"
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

type Module struct {
	Deps
	trafficToday func(context.Context, []string) (map[string]*TrafficAmount, error)
}

// RegisterTrafficToday supplies the optional, batched traffic lookup before serving requests.
func (m *Module) RegisterTrafficToday(lookup func(context.Context, []string) (map[string]*TrafficAmount, error)) {
	m.trafficToday = lookup
}

var (
	_ Service            = (*Module)(nil)
	_ frpc.ProxySource   = (*Module)(nil)
	_ frpc.TunnelCounter = (*Module)(nil)
	_ frps.TunnelChecker = (*Module)(nil)
)

func New(d Deps) *Module {
	m := &Module{Deps: d}
	if d.Servers != nil {
		d.Servers.RegisterTunnelChecker(m)
	}
	if d.Gateway != nil {
		d.Gateway.Handle(protocol.TypeInstanceStatus, m.handleStatus)
		d.Gateway.OnConnect(m.onConnect)
	}
	return m
}
