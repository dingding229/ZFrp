package tunnel

import (
	"context"
	"net/netip"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/frpc"
	"github.com/dingding229/ZFrp/backend/internal/frps"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

// These read interfaces are also implemented by O2, without coupling the
// interfaces-only branch to the full instance/FRP deployment implementation.
type nodeServers interface {
	ListByNode(context.Context, store.Querier, string) ([]frps.Server, error)
}
type serverAddresses interface{ ListenerAddresses() (string, string) }

func listenerIPs(s frps.Server) (bind, proxy netip.Addr) {
	bind = netip.IPv6Unspecified()
	proxy = bind // conservative fallback on the baseline
	if a, ok := any(s).(serverAddresses); ok {
		b, p := a.ListenerAddresses()
		if v, e := netip.ParseAddr(b); e == nil {
			bind = v.Unmap()
		}
		proxy = bind
		if v, e := netip.ParseAddr(p); e == nil {
			proxy = v.Unmap()
		}
	}
	return bind, proxy
}
func serverOwnSocket(s frps.Server, r frps.ReservedPort) netip.Addr {
	bind, proxy := listenerIPs(s)
	switch r.Name {
	case "bind_port", "kcp_bind_port", "quic_bind_port":
		return bind
	case "vhost_http_port", "vhost_https_port", "tcpmux_connect_port":
		if r.Port == s.BindPort {
			return bind
		}
		return proxy
	}
	return bind
}
func visitorProtocol(v visitorRow) string {
	if v.Type == "sudp" {
		return "udp"
	}
	return "tcp"
}

type visitorSocket struct {
	id, protocol string
	port         int
	ip           netip.Addr
}

func (m *Module) localVisitorSockets(ctx context.Context, q store.Querier, nodeID string) ([]visitorSocket, error) {
	if nodeID == "" {
		return nil, nil
	}
	vs, err := readRows(ctx, q, scanVisitor, visitorSelect+` ORDER BY v.id`)
	if err != nil {
		return nil, err
	}
	clients := map[string]frpc.Client{}
	out := []visitorSocket{}
	for _, v := range vs {
		c, ok := clients[v.FrpcID]
		if !ok {
			c, err = m.Clients.Get(ctx, q, v.FrpcID)
			if err != nil {
				return nil, err
			}
			clients[v.FrpcID] = c
		}
		if c.NodeID != nodeID {
			continue
		}
		ip, err := bindIP(v.BindAddr)
		if err != nil {
			return nil, err
		}
		out = append(out, visitorSocket{v.ID, visitorProtocol(v), v.BindPort, ip})
	}
	return out, nil
}
func (m *Module) localVisitorPorts(ctx context.Context, q store.Querier, s frps.Server, typ string) (map[int]string, error) {
	if !isPort(typ) {
		return nil, nil
	}
	vs, err := m.localVisitorSockets(ctx, q, s.NodeID)
	if err != nil {
		return nil, err
	}
	_, proxy := listenerIPs(s)
	out := map[int]string{}
	for _, v := range vs {
		if v.protocol == typ && bindOverlap(v.ip, proxy) {
			out[v.port] = v.id
		}
	}
	return out, nil
}
func (m *Module) checkVisitorServerSockets(ctx context.Context, q store.Querier, v visitorRow, nodeID string, ip netip.Addr) error {
	provider, ok := m.Servers.(nodeServers)
	if !ok {
		return apierr.NotImplemented("frps.list_by_node_in_transaction")
	}
	servers, err := provider.ListByNode(ctx, q, nodeID)
	if err != nil {
		return err
	}
	protocol := visitorProtocol(v)
	for _, s := range servers {
		for _, r := range s.ReservedPorts() {
			if r.Protocol == protocol && r.Port == v.BindPort && bindOverlap(ip, serverOwnSocket(s, r)) {
				return apierr.Conflict("port_reserved", "该节点的监听端口已被 frps 自身使用（"+r.Name+"）")
			}
		}
		_, proxy := listenerIPs(s)
		if !bindOverlap(ip, proxy) {
			continue
		}
		var id string
		if err := q.QueryRowContext(ctx, `SELECT COALESCE((SELECT id FROM tunnels WHERE frps_id=? AND type=? AND remote_port=? LIMIT 1),'')`, s.ID, protocol, v.BindPort).Scan(&id); err != nil {
			return err
		}
		if id != "" {
			return apierr.Conflict("port_conflict", "该节点的监听端口已被 frps 上的隧道使用")
		}
	}
	return nil
}
