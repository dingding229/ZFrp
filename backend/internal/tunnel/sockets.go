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

type peerSocket struct {
	visitorSocket
	reserved bool
}

func (m *Module) serversOnNode(ctx context.Context, q store.Querier, nodeID string) ([]frps.Server, error) {
	if nodeID == "" {
		return nil, nil
	}
	provider, ok := m.Servers.(nodeServers)
	if !ok {
		return nil, apierr.NotImplemented("frps.list_by_node_in_transaction")
	}
	return provider.ListByNode(ctx, q, nodeID)
}
func (m *Module) peerServerSockets(ctx context.Context, q store.Querier, s frps.Server) ([]peerSocket, error) {
	peers, err := m.serversOnNode(ctx, q, s.NodeID)
	if err != nil {
		return nil, err
	}
	var out []peerSocket
	for _, peer := range peers {
		if peer.ID == s.ID {
			continue
		}
		for _, r := range peer.ReservedPorts() {
			out = append(out, peerSocket{visitorSocket{"", r.Protocol, r.Port, serverOwnSocket(peer, r)}, true})
		}
		_, ip := listenerIPs(peer)
		ports, err := readRows(ctx, q, func(row scanner) (visitorSocket, error) {
			v := visitorSocket{ip: ip}
			err := row.Scan(&v.id, &v.protocol, &v.port)
			return v, err
		}, `SELECT id,type,remote_port FROM tunnels WHERE frps_id=? AND remote_port IS NOT NULL ORDER BY id`, peer.ID)
		if err != nil {
			return nil, err
		}
		for _, v := range ports {
			out = append(out, peerSocket{v, false})
		}
	}
	return out, nil
}
func blockedFromSockets(s frps.Server, typ string, vs []visitorSocket, peers []peerSocket) map[int]conflict {
	_, proxy := listenerIPs(s)
	out := map[int]conflict{}
	for _, v := range vs {
		if v.protocol == typ && bindOverlap(v.ip, proxy) {
			out[v.port] = issue("remote_port", "port_conflict", "frps 所在节点的监听端口已被访问端使用", "")
		}
	}
	for _, v := range peers {
		if v.protocol == typ && bindOverlap(v.ip, proxy) {
			if v.reserved {
				out[v.port] = issue("remote_port", "port_reserved", "端口已被同节点的另一台 frps 自身使用", "")
			} else {
				out[v.port] = issue("remote_port", "port_conflict", "端口已被同节点的另一台 frps 上的隧道使用", v.id)
			}
		}
	}
	return out
}
func (m *Module) blockedProxyPorts(ctx context.Context, q store.Querier, s frps.Server, typ string) (map[int]conflict, error) {
	if !isPort(typ) {
		return nil, nil
	}
	vs, err := m.localVisitorSockets(ctx, q, s.NodeID)
	if err != nil {
		return nil, err
	}
	peers, err := m.peerServerSockets(ctx, q, s)
	if err != nil {
		return nil, err
	}
	return blockedFromSockets(s, typ, vs, peers), nil
}

func (m *Module) checkVisitorServerSockets(ctx context.Context, q store.Querier, v visitorRow, nodeID string, ip netip.Addr) error {
	servers, err := m.serversOnNode(ctx, q, nodeID)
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
