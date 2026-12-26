package frpc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/frps"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const kind = protocol.KindFRPC

var errNotFound = apierr.NotFound("frpc")

// Options 与 openapi 中的 FrpcOptions 对应，为空的字段使用 frp 默认值。
type Options struct {
	ServerAddrOverride *string           `json:"server_addr_override,omitempty"`
	DNSServer          *string           `json:"dns_server,omitempty"`
	NatHoleSTUNServer  *string           `json:"nat_hole_stun_server,omitempty"`
	Transport          *TransportOptions `json:"transport,omitempty"`
	LogLevel           *string           `json:"log_level,omitempty"`
	LogMaxDays         *int              `json:"log_max_days,omitempty"`
}

type TransportOptions struct {
	PoolCount         *int `json:"pool_count,omitempty"`
	DialServerTimeout *int `json:"dial_server_timeout,omitempty"`
	HeartbeatInterval *int `json:"heartbeat_interval,omitempty"`
	HeartbeatTimeout  *int `json:"heartbeat_timeout,omitempty"`
}

// client 是数据库中的完整记录。
type client struct {
	Client
	Protocol  string
	Options   Options
	CreatedAt time.Time
	UpdatedAt time.Time
}

func queryClients(ctx context.Context, q store.Querier, where string, args ...any) ([]client, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, node_id, frps_id, transport_protocol, options, created_at, updated_at FROM frpc_clients `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []client
	for rows.Next() {
		var c client
		var options string
		var created, updated int64
		if err := rows.Scan(&c.ID, &c.NodeID, &c.FrpsID, &c.Protocol, &options, &created, &updated); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(options), &c.Options); err != nil {
			return nil, err
		}
		c.CreatedAt, c.UpdatedAt = store.FromMillis(created), store.FromMillis(updated)
		out = append(out, c)
	}
	return out, rows.Err()
}

func (m *Module) load(ctx context.Context, q store.Querier, id string) (client, instance.Instance, error) {
	list, err := queryClients(ctx, q, "WHERE id = ?", id)
	if err != nil {
		return client{}, instance.Instance{}, err
	}
	if len(list) == 0 {
		return client{}, instance.Instance{}, errNotFound
	}
	i, err := m.Instances.Lookup(ctx, q, id)
	list[0].Name = i.Name
	return list[0], i, err
}

func (m *Module) Get(ctx context.Context, q store.Querier, id string) (Client, error) {
	c, _, err := m.load(ctx, q, id)
	return c.Client, err
}

func (m *Module) List(ctx context.Context) ([]Client, error) {
	list, _, err := m.listAll(ctx)
	out := make([]Client, len(list))
	for i, c := range list {
		out[i] = c.Client
	}
	return out, err
}

func (m *Module) listAll(ctx context.Context) ([]client, map[string]instance.Instance, error) {
	instances, err := m.Instances.List(ctx)
	if err != nil {
		return nil, nil, err
	}
	byID := make(map[string]instance.Instance, len(instances))
	for _, i := range instances {
		byID[i.ID] = i
	}
	list, err := queryClients(ctx, m.DB, "ORDER BY created_at, id")
	if err != nil {
		return nil, nil, err
	}
	out := list[:0]
	for _, c := range list {
		if i, ok := byID[c.ID]; ok { // 两次查询之间可能刚被删除或新建
			c.Name = i.Name
			out = append(out, c)
		}
	}
	return out, byID, nil
}

func (m *Module) counts(ctx context.Context, q store.Querier) (map[string]TunnelCount, error) {
	if m.counter == nil { // tunnel 模块尚未实现时不可能有隧道
		return nil, nil
	}
	return m.counter.CountByFrpc(ctx, q)
}

// statusClientIDs uses the UNIQUE (node_id, frps_id) index. The composite
// foreign key to instances guarantees the ownership and lifetime of each ID.
const statusClientIDs = `SELECT id FROM frpc_clients WHERE node_id = ?`

// StatusClientIDs returns only the instances owned by this reporting node,
// including stopped and deleting instances until they are actually removed.
// The caller supplies its transaction so the membership and status writes
// use the same snapshot without borrowing a second database connection.
func (m *Module) StatusClientIDs(ctx context.Context, q store.Querier, nodeID string) ([]string, error) {
	rows, err := q.QueryContext(ctx, statusClientIDs, nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (m *Module) ClientIDs(ctx context.Context, q store.Querier, frpsID string) ([]string, error) {
	list, err := queryClients(ctx, q, "WHERE frps_id = ? ORDER BY id", frpsID)
	ids := make([]string, len(list))
	for i, c := range list {
		ids[i] = c.ID
	}
	return ids, err
}

func (m *Module) CountByFrps(ctx context.Context, q store.Querier) (map[string]frps.ClientCount, error) {
	list, err := queryClients(ctx, q, "")
	if err != nil {
		return nil, err
	}
	tunnels, err := m.counts(ctx, q)
	if err != nil {
		return nil, err
	}
	out := map[string]frps.ClientCount{}
	for _, c := range list {
		n := out[c.FrpsID]
		n.Clients++
		n.Tunnels += tunnels[c.ID].Tunnels
		out[c.FrpsID] = n
	}
	return out, nil
}

// CheckServerChange 在 frps 关闭某种连接协议时，找出正在使用它的 frpc。
func (m *Module) CheckServerChange(ctx context.Context, q store.Querier, proposed frps.Server) error {
	list, err := queryClients(ctx, q, "WHERE frps_id = ?", proposed.ID)
	if err != nil {
		return err
	}
	var affected []apierr.FieldError
	for _, c := range list {
		if serverPort(proposed, c.Protocol) == 0 {
			i, err := m.Instances.Lookup(ctx, q, c.ID)
			if err != nil {
				return err
			}
			affected = append(affected, apierr.FieldError{Field: c.ID, Code: "transport_unavailable", Message: "“" + i.Name + "”正在使用 " + c.Protocol})
		}
	}
	if len(affected) == 0 {
		return nil
	}
	return &apierr.Error{Status: http.StatusConflict, Code: "clients_affected", Message: "有 frpc 会因此无法连接", Fields: affected}
}

// serverPort 返回该协议连接的 frps 端口，0 表示 frps 没有启用。
//
// frps 不处理 wss 的 TLS，需要在它前面放置 HTTPS 反向代理。代理转发过来的已是明文 WebSocket，
// 因此 frps 要求 TLS 时会拒绝。
func serverPort(s frps.Server, proto string) int {
	switch proto {
	case "kcp":
		return s.KCPBindPort
	case "quic":
		return s.QUICBindPort
	case "wss":
		if s.TLSForce {
			return 0
		}
	}
	return s.BindPort
}

func unavailable(proto string) string {
	if proto == "wss" {
		return "该 frps 要求 TLS（tls_force），不能使用 wss"
	}
	return "该 frps 没有启用 " + proto
}

func (m *Module) insert(ctx context.Context, tx store.Querier, c client) error {
	options, err := json.Marshal(c.Options)
	if err != nil {
		return err
	}
	now := store.Millis(time.Now())
	_, err = tx.ExecContext(ctx, `INSERT INTO frpc_clients (id, node_id, frps_id, transport_protocol, options, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, c.ID, c.NodeID, c.FrpsID, c.Protocol, string(options), now, now)
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: frpc_clients.node_id, frpc_clients.frps_id") {
		return apierr.Conflict("already_connected", "该设备已连接这台 frps")
	}
	return err
}

func (m *Module) save(ctx context.Context, tx store.Querier, c client) error {
	options, err := json.Marshal(c.Options)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE frpc_clients SET transport_protocol = ?, options = ?, updated_at = ? WHERE id = ?`,
		c.Protocol, string(options), store.Millis(time.Now()), c.ID)
	return err
}

// config 是 frpc 的 JSON 配置，字段名与官方一致。本机字段由 agent 补充，见 protocol.InstanceApply。
type config struct {
	ClientID          string            `json:"clientID"`
	ServerAddr        string            `json:"serverAddr"`
	ServerPort        int               `json:"serverPort"`
	DNSServer         *string           `json:"dnsServer,omitempty"`
	NatHoleSTUNServer *string           `json:"natHoleStunServer,omitempty"`
	UDPPacketSize     int               `json:"udpPacketSize,omitempty"`
	Transport         configTransport   `json:"transport"`
	Log               configLog         `json:"log,omitzero"`
	Proxies           []json.RawMessage `json:"proxies,omitempty"`
	Visitors          []json.RawMessage `json:"visitors,omitempty"`
}

type configTransport struct {
	Protocol          string `json:"protocol"`
	TCPMux            *bool  `json:"tcpMux,omitempty"`
	PoolCount         *int   `json:"poolCount,omitempty"`
	DialServerTimeout *int   `json:"dialServerTimeout,omitempty"`
	HeartbeatInterval *int   `json:"heartbeatInterval,omitempty"`
	HeartbeatTimeout  *int   `json:"heartbeatTimeout,omitempty"`
}

type configLog struct {
	Level   *string `json:"level,omitempty"`
	MaxDays *int    `json:"maxDays,omitempty"`
}

func (m *Module) Render(ctx context.Context, q store.Querier, id string) (instance.Rendered, error) {
	var none instance.Rendered
	c, _, err := m.load(ctx, q, id)
	if err != nil {
		return none, err
	}
	s, err := m.Servers.Get(ctx, q, c.FrpsID)
	if err != nil {
		return none, err
	}
	token, err := m.Servers.AuthToken(ctx, q, c.FrpsID)
	if err != nil {
		return none, err
	}
	if m.source == nil {
		return none, errors.New("没有注册隧道来源")
	}
	proxies, err := m.source.ProxiesFor(ctx, q, id)
	if err != nil {
		// Never turn a source failure into an empty config that removes live proxies.
		return none, err
	}
	cfg := config{
		ClientID: c.ID, ServerAddr: s.PublicHost, ServerPort: serverPort(s, c.Protocol), UDPPacketSize: s.UDPPacketSize,
		DNSServer: c.Options.DNSServer, NatHoleSTUNServer: c.Options.NatHoleSTUNServer,
		Transport: configTransport{Protocol: c.Protocol, TCPMux: s.TCPMux},
		Log:       configLog{Level: c.Options.LogLevel, MaxDays: c.Options.LogMaxDays},
		Proxies:   proxies.Proxies, Visitors: proxies.Visitors,
	}
	if cfg.ServerPort == 0 {
		return none, apierr.Conflict("transport_unavailable", unavailable(c.Protocol))
	}
	if a := c.Options.ServerAddrOverride; a != nil && *a != "" {
		cfg.ServerAddr = *a
	}
	if t := c.Options.Transport; t != nil {
		cfg.Transport.PoolCount, cfg.Transport.DialServerTimeout = t.PoolCount, t.DialServerTimeout
		cfg.Transport.HeartbeatInterval, cfg.Transport.HeartbeatTimeout = t.HeartbeatInterval, t.HeartbeatTimeout
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return none, err
	}
	link, err := json.Marshal([]any{cfg.ServerAddr, cfg.ServerPort, cfg.Transport.Protocol, cfg.Transport.TCPMux, token})
	if err != nil {
		return none, err
	}
	key := sha256.Sum256(link)
	return instance.Rendered{Config: string(raw), AuthToken: token, DependsOn: c.FrpsID, LinkKey: hex.EncodeToString(key[:])}, nil
}

// validHostPort 检查“主机:端口”。ipOnly 时主机必须为 IP 且端口可省略。
func validHostPort(s string, ipOnly bool) bool {
	if ipOnly && instance.ValidIP(s) {
		return true
	}
	host, port, err := net.SplitHostPort(s)
	n, perr := strconv.Atoi(port)
	if err != nil || perr != nil || n < 1 || n > 65535 {
		return false
	}
	return instance.ValidIP(host) || (!ipOnly && instance.ValidDomain(host))
}
