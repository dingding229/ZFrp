package frps

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

var errNotFound = apierr.NotFound("frps")

// Options 与 openapi 中的 FrpsOptions 对应，为空的字段使用 frp 默认值。
type Options struct {
	ProxyBindAddr          *string           `json:"proxy_bind_addr,omitempty"`
	VhostHTTPTimeout       *int              `json:"vhost_http_timeout,omitempty"`
	TCPMuxPassthrough      *bool             `json:"tcpmux_passthrough,omitempty"`
	MaxPortsPerClient      *int              `json:"max_ports_per_client,omitempty"`
	UserConnTimeout        *int              `json:"user_conn_timeout,omitempty"`
	UDPPacketSize          *int              `json:"udp_packet_size,omitempty"`
	DetailedErrorsToClient *bool             `json:"detailed_errors_to_client,omitempty"`
	Transport              *TransportOptions `json:"transport,omitempty"`
	LogLevel               *string           `json:"log_level,omitempty"`
	LogMaxDays             *int              `json:"log_max_days,omitempty"`
}

type TransportOptions struct {
	TCPMux           *bool `json:"tcp_mux,omitempty"`
	MaxPoolCount     *int  `json:"max_pool_count,omitempty"`
	HeartbeatTimeout *int  `json:"heartbeat_timeout,omitempty"`
	TLSForce         *bool `json:"tls_force,omitempty"`
}

// server 是数据库中的完整记录。
type server struct {
	Server
	Options   Options
	CreatedAt time.Time
	UpdatedAt time.Time
}

// sync 把 frpc 必须一致的选项同步到 Server。
func (s *server) sync() {
	s.UDPPacketSize, s.TCPMux, s.TLSForce, s.ProxyBindAddr = 0, nil, false, s.BindAddr
	if a := s.Options.ProxyBindAddr; a != nil && *a != "" {
		s.ProxyBindAddr = *a
	}
	if s.Options.UDPPacketSize != nil {
		s.UDPPacketSize = *s.Options.UDPPacketSize
	}
	if t := s.Options.Transport; t != nil {
		s.TCPMux, s.TLSForce = t.TCPMux, t.TLSForce != nil && *t.TLSForce
	}
}

const selectServer = `SELECT id, public_host, bind_addr, bind_port, COALESCE(kcp_bind_port, 0), COALESCE(quic_bind_port, 0),
	COALESCE(vhost_http_port, 0), COALESCE(vhost_https_port, 0), COALESCE(tcpmux_connect_port, 0), subdomain_host, options,
	created_at, updated_at FROM frps_servers`

func queryServers(ctx context.Context, q store.Querier, where string, args ...any) ([]server, error) {
	rows, err := q.QueryContext(ctx, selectServer+" "+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []server
	index := map[string]int{}
	for rows.Next() {
		var s server
		var options string
		var created, updated int64
		if err := rows.Scan(&s.ID, &s.PublicHost, &s.BindAddr, &s.BindPort, &s.KCPBindPort, &s.QUICBindPort, &s.VhostHTTPPort,
			&s.VhostHTTPSPort, &s.TCPMuxConnectPort, &s.SubdomainHost, &options, &created, &updated); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(options), &s.Options); err != nil {
			return nil, err
		}
		s.CreatedAt, s.UpdatedAt = store.FromMillis(created), store.FromMillis(updated)
		s.sync()
		index[s.ID] = len(out)
		out = append(out, s)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	ports, err := q.QueryContext(ctx, `SELECT frps_id, port_start, port_end FROM frps_allow_ports ORDER BY frps_id, port_start`)
	if err != nil {
		return nil, err
	}
	defer ports.Close()
	for ports.Next() {
		var id string
		var r PortRange
		if err := ports.Scan(&id, &r.Start, &r.End); err != nil {
			return nil, err
		}
		if i, ok := index[id]; ok {
			out[i].AllowPorts = append(out[i].AllowPorts, r)
		}
	}
	return out, ports.Err()
}

func (m *Module) load(ctx context.Context, q store.Querier, id string) (server, instance.Instance, error) {
	list, err := queryServers(ctx, q, "WHERE id = ?", id)
	if err != nil {
		return server{}, instance.Instance{}, err
	}
	if len(list) == 0 {
		return server{}, instance.Instance{}, errNotFound
	}
	s := list[0]
	i, err := m.Instances.Lookup(ctx, q, id)
	s.NodeID, s.Name = i.NodeID, i.Name
	return s, i, err
}

func (m *Module) Get(ctx context.Context, q store.Querier, id string) (Server, error) {
	s, _, err := m.load(ctx, q, id)
	return s.Server, err
}

func (m *Module) List(ctx context.Context) ([]Server, error) {
	list, _, err := m.listAll(ctx)
	out := make([]Server, len(list))
	for i, s := range list {
		out[i] = s.Server
	}
	return out, err
}

func (m *Module) ListByNode(ctx context.Context, q store.Querier, nodeID string) ([]Server, error) {
	list, err := queryServers(ctx, q, "WHERE id IN (SELECT id FROM instances WHERE node_id = ?) ORDER BY created_at, id", nodeID)
	if err != nil {
		return nil, err
	}
	out := make([]Server, len(list))
	for i, s := range list {
		ins, err := m.Instances.Lookup(ctx, q, s.ID)
		if err != nil {
			return nil, err
		}
		s.NodeID, s.Name = ins.NodeID, ins.Name
		out[i] = s.Server
	}
	return out, nil
}

func (m *Module) listAll(ctx context.Context) ([]server, map[string]instance.Instance, error) {
	instances, err := m.Instances.List(ctx)
	if err != nil {
		return nil, nil, err
	}
	byID := make(map[string]instance.Instance, len(instances))
	for _, i := range instances {
		byID[i.ID] = i
	}
	list, err := queryServers(ctx, m.DB, "ORDER BY created_at, id")
	if err != nil {
		return nil, nil, err
	}
	out := list[:0]
	for _, s := range list {
		if i, ok := byID[s.ID]; ok { // 两次查询之间可能刚被删除或新建
			s.NodeID, s.Name = i.NodeID, i.Name
			out = append(out, s)
		}
	}
	return out, byID, nil
}

func tokenContext(id string) string { return "frps_servers.auth_token:" + id }

func (m *Module) AuthToken(ctx context.Context, q store.Querier, id string) (string, error) {
	var sealed []byte
	err := q.QueryRowContext(ctx, `SELECT auth_token_enc FROM frps_servers WHERE id = ?`, id).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errNotFound
	}
	if err != nil {
		return "", err
	}
	raw, err := m.Secrets.Open(tokenContext(id), sealed)
	return string(raw), err
}

func newToken() string { return rand.Text() + rand.Text() }

func nullPort(p int) any {
	if p == 0 {
		return nil
	}
	return p
}

// save 插入或更新一台 frps，不含 token。sealedToken 非空时一并写入，新建时必须提供。
func (m *Module) save(ctx context.Context, tx store.Querier, s server, sealedToken []byte) error {
	options, err := json.Marshal(s.Options)
	if err != nil {
		return err
	}
	now := store.Millis(time.Now())
	values := []any{s.PublicHost, s.BindAddr, s.BindPort, nullPort(s.KCPBindPort), nullPort(s.QUICBindPort), nullPort(s.VhostHTTPPort),
		nullPort(s.VhostHTTPSPort), nullPort(s.TCPMuxConnectPort), s.SubdomainHost, string(options), now}
	if sealedToken != nil {
		_, err = tx.ExecContext(ctx, `INSERT INTO frps_servers (public_host, bind_addr, bind_port, kcp_bind_port, quic_bind_port, vhost_http_port,
			vhost_https_port, tcpmux_connect_port, subdomain_host, options, updated_at, created_at, id, auth_token_enc)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, append(values, now, s.ID, sealedToken)...)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE frps_servers SET public_host = ?, bind_addr = ?, bind_port = ?, kcp_bind_port = ?, quic_bind_port = ?,
			vhost_http_port = ?, vhost_https_port = ?, tcpmux_connect_port = ?, subdomain_host = ?, options = ?, updated_at = ? WHERE id = ?`,
			append(values, s.ID)...)
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM frps_allow_ports WHERE frps_id = ?`, s.ID); err != nil {
		return err
	}
	for _, r := range s.AllowPorts {
		if _, err := tx.ExecContext(ctx, `INSERT INTO frps_allow_ports (frps_id, port_start, port_end) VALUES (?, ?, ?)`, s.ID, r.Start, r.End); err != nil {
			return err
		}
	}
	return nil
}

// config 是 frps 的 JSON 配置，字段名与官方一致。本机字段由 agent 补充，见 protocol.InstanceApply。
type config struct {
	BindAddr               string          `json:"bindAddr"`
	BindPort               int             `json:"bindPort"`
	KCPBindPort            int             `json:"kcpBindPort,omitempty"`
	QUICBindPort           int             `json:"quicBindPort,omitempty"`
	ProxyBindAddr          *string         `json:"proxyBindAddr,omitempty"`
	VhostHTTPPort          int             `json:"vhostHTTPPort,omitempty"`
	VhostHTTPTimeout       *int            `json:"vhostHTTPTimeout,omitempty"`
	VhostHTTPSPort         int             `json:"vhostHTTPSPort,omitempty"`
	TCPMuxHTTPConnectPort  int             `json:"tcpmuxHTTPConnectPort,omitempty"`
	TCPMuxPassthrough      *bool           `json:"tcpmuxPassthrough,omitempty"`
	SubDomainHost          string          `json:"subDomainHost,omitempty"`
	DetailedErrorsToClient *bool           `json:"detailedErrorsToClient,omitempty"`
	MaxPortsPerClient      *int            `json:"maxPortsPerClient,omitempty"`
	UserConnTimeout        *int            `json:"userConnTimeout,omitempty"`
	UDPPacketSize          *int            `json:"udpPacketSize,omitempty"`
	AllowPorts             []PortRange     `json:"allowPorts,omitempty"`
	Transport              configTransport `json:"transport,omitzero"`
	Log                    configLog       `json:"log,omitzero"`
}

type configTransport struct {
	TCPMux           *bool     `json:"tcpMux,omitempty"`
	MaxPoolCount     *int      `json:"maxPoolCount,omitempty"`
	HeartbeatTimeout *int      `json:"heartbeatTimeout,omitempty"`
	TLS              configTLS `json:"tls,omitzero"`
}

type configTLS struct {
	Force *bool `json:"force,omitempty"`
}

type configLog struct {
	Level   *string `json:"level,omitempty"`
	MaxDays *int    `json:"maxDays,omitempty"`
}

func (s server) config() config {
	o := s.Options
	c := config{
		BindAddr: s.BindAddr, BindPort: s.BindPort, KCPBindPort: s.KCPBindPort, QUICBindPort: s.QUICBindPort,
		ProxyBindAddr: o.ProxyBindAddr, VhostHTTPPort: s.VhostHTTPPort, VhostHTTPTimeout: o.VhostHTTPTimeout,
		VhostHTTPSPort: s.VhostHTTPSPort, TCPMuxHTTPConnectPort: s.TCPMuxConnectPort, TCPMuxPassthrough: o.TCPMuxPassthrough,
		SubDomainHost: s.SubdomainHost, DetailedErrorsToClient: o.DetailedErrorsToClient, MaxPortsPerClient: o.MaxPortsPerClient,
		UserConnTimeout: o.UserConnTimeout, UDPPacketSize: o.UDPPacketSize, AllowPorts: s.AllowPorts,
		Log: configLog{Level: o.LogLevel, MaxDays: o.LogMaxDays},
	}
	if t := o.Transport; t != nil {
		c.Transport = configTransport{TCPMux: t.TCPMux, MaxPoolCount: t.MaxPoolCount, HeartbeatTimeout: t.HeartbeatTimeout, TLS: configTLS{Force: t.TLSForce}}
	}
	return c
}

func (m *Module) Render(ctx context.Context, q store.Querier, id string) (instance.Rendered, error) {
	s, _, err := m.load(ctx, q, id)
	if err != nil {
		return instance.Rendered{}, err
	}
	if err := m.portsReleased(ctx, q, s); err != nil {
		return instance.Rendered{}, err
	}
	token, err := m.AuthToken(ctx, q, id)
	if err != nil {
		return instance.Rendered{}, err
	}
	raw, err := json.Marshal(s.config())
	return instance.Rendered{Config: string(raw), AuthToken: token}, err
}

// portsReleased 确认同一节点的其他 frps 已让出本实例要用的端口。
// 保存时的检查只看期望的端口：对方改用新端口的配置可能还没生效，也可能已经回滚，此时启动必然失败。
func (m *Module) portsReleased(ctx context.Context, q store.Querier, s server) error {
	list, err := m.ListByNode(ctx, q, s.NodeID)
	if err != nil {
		return err
	}
	for _, other := range list {
		if other.ID == s.ID {
			continue
		}
		raw, err := m.Instances.RunningConfig(ctx, q, other.ID)
		if err != nil {
			return err
		}
		if raw == "" {
			continue
		}
		var running config
		if err := json.Unmarshal([]byte(raw), &running); err != nil {
			return err
		}
		o := running.server()
		for _, a := range s.ReservedPorts() {
			for _, b := range o.ReservedPorts() {
				if a.Protocol == b.Protocol && a.Port == b.Port && overlap(s.addr(a.Name), o.addr(b.Name)) {
					return apierr.Conflict("port_occupied", fmt.Sprintf("端口 %d 仍被同一节点上运行中的“%s”占用，等它的新配置生效后再下发", a.Port, other.Name))
				}
			}
		}
	}
	return nil
}

// server 还原监听地址与端口，其余字段为空。
func (c config) server() server {
	s := server{Server: Server{BindAddr: c.BindAddr, BindPort: c.BindPort, KCPBindPort: c.KCPBindPort, QUICBindPort: c.QUICBindPort,
		VhostHTTPPort: c.VhostHTTPPort, VhostHTTPSPort: c.VhostHTTPSPort, TCPMuxConnectPort: c.TCPMuxHTTPConnectPort},
		Options: Options{ProxyBindAddr: c.ProxyBindAddr}}
	s.sync()
	return s
}

const kind = protocol.KindFRPS

// ImportCandidates lists managed frps addresses from the caller’s snapshot.
func (m *Module) ImportCandidates(ctx context.Context, q store.Querier) ([]Server, error) {
	list, err := queryServers(ctx, q, "ORDER BY id")
	if err != nil {
		return nil, err
	}
	out := make([]Server, 0, len(list))
	for _, s := range list {
		i, err := m.Instances.Lookup(ctx, q, s.ID)
		if err != nil {
			return nil, err
		}
		if !i.Deleting {
			s.Name = i.Name
			out = append(out, s.Server)
		}
	}
	return out, nil
}
