package frps

import (
	"cmp"
	"context"
	"database/sql"
	"net/http"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

// fields 与 openapi 中的 FrpsFields 对应。
type fields struct {
	Name              instance.Optional[string]      `json:"name"`
	PublicHost        instance.Optional[string]      `json:"public_host"`
	BindAddr          instance.Optional[string]      `json:"bind_addr"`
	BindPort          instance.Optional[int]         `json:"bind_port"`
	KCPBindPort       instance.Optional[int]         `json:"kcp_bind_port"`
	QUICBindPort      instance.Optional[int]         `json:"quic_bind_port"`
	VhostHTTPPort     instance.Optional[int]         `json:"vhost_http_port"`
	VhostHTTPSPort    instance.Optional[int]         `json:"vhost_https_port"`
	TCPMuxConnectPort instance.Optional[int]         `json:"tcpmux_connect_port"`
	SubdomainHost     instance.Optional[string]      `json:"subdomain_host"`
	AllowPorts        instance.Optional[[]PortRange] `json:"allow_ports"`
	Options           instance.Optional[Options]     `json:"options"`
}

type createRequest struct {
	fields
	NodeID     string  `json:"node_id"`
	AuthToken  *string `json:"auth_token"`
	FRPVersion string  `json:"frp_version"`
}

type view struct {
	ID                string        `json:"id"`
	NodeID            string        `json:"node_id"`
	Name              string        `json:"name"`
	PublicHost        string        `json:"public_host"`
	BindAddr          string        `json:"bind_addr"`
	BindPort          int           `json:"bind_port"`
	KCPBindPort       *int          `json:"kcp_bind_port"`
	QUICBindPort      *int          `json:"quic_bind_port"`
	VhostHTTPPort     *int          `json:"vhost_http_port"`
	VhostHTTPSPort    *int          `json:"vhost_https_port"`
	TCPMuxConnectPort *int          `json:"tcpmux_connect_port"`
	SubdomainHost     string        `json:"subdomain_host"`
	AllowPorts        []PortRange   `json:"allow_ports"`
	Options           Options       `json:"options"`
	Instance          instance.View `json:"instance"`
	FrpcCount         int           `json:"frpc_count"`
	TunnelCount       int           `json:"tunnel_count"`
	CreatedAt         time.Time     `json:"created_at"`
	UpdatedAt         time.Time     `json:"updated_at"`
}

func (m *Module) view(s server, i instance.Instance, n ClientCount) view {
	port := func(p int) *int {
		if p == 0 {
			return nil
		}
		return &p
	}
	return view{ID: s.ID, NodeID: s.NodeID, Name: s.Name, PublicHost: s.PublicHost, BindAddr: s.BindAddr, BindPort: s.BindPort,
		KCPBindPort: port(s.KCPBindPort), QUICBindPort: port(s.QUICBindPort), VhostHTTPPort: port(s.VhostHTTPPort),
		VhostHTTPSPort: port(s.VhostHTTPSPort), TCPMuxConnectPort: port(s.TCPMuxConnectPort), SubdomainHost: s.SubdomainHost,
		AllowPorts: append([]PortRange{}, s.AllowPorts...), Options: s.Options, Instance: m.Instances.View(i),
		FrpcCount: n.Clients, TunnelCount: n.Tunnels, CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt}
}

// set 把请求中出现的字段写入 s。
func (f fields) set(s *server, c *instance.Checker) {
	str := func(o instance.Optional[string], name string, dst *string) {
		if o.Set {
			c.Require(!o.Null, name, "不能为 null")
			*dst = o.V
		}
	}
	str(f.Name, "name", &s.Name)
	str(f.PublicHost, "public_host", &s.PublicHost)
	str(f.BindAddr, "bind_addr", &s.BindAddr)
	str(f.SubdomainHost, "subdomain_host", &s.SubdomainHost)
	s.SubdomainHost = strings.ToLower(s.SubdomainHost)
	for _, p := range []struct {
		o        instance.Optional[int]
		name     string
		dst      *int
		nullable bool
	}{
		{f.BindPort, "bind_port", &s.BindPort, false},
		{f.KCPBindPort, "kcp_bind_port", &s.KCPBindPort, true},
		{f.QUICBindPort, "quic_bind_port", &s.QUICBindPort, true},
		{f.VhostHTTPPort, "vhost_http_port", &s.VhostHTTPPort, true},
		{f.VhostHTTPSPort, "vhost_https_port", &s.VhostHTTPSPort, true},
		{f.TCPMuxConnectPort, "tcpmux_connect_port", &s.TCPMuxConnectPort, true},
	} {
		if p.o.Set {
			ok := p.o.V >= 1 && p.o.V <= 65535
			c.Require(ok || (p.o.Null && p.nullable), p.name, "端口范围为 1 至 65535")
			*p.dst = p.o.V
		}
	}
	if f.AllowPorts.Set {
		c.Require(!f.AllowPorts.Null, "allow_ports", "不能为 null")
		s.AllowPorts = slices.Clone(f.AllowPorts.V)
	}
	if f.Options.Set {
		c.Require(!f.Options.Null, "options", "不能为 null")
		s.Options = f.Options.V
	}
	s.sync()
}

func (s *server) validate(c *instance.Checker) {
	c.Require(instance.ValidName(s.Name), "name", "名称为 1 至 64 个字符，首尾不能有空格")
	c.Require(instance.ValidHost(s.PublicHost), "public_host", "应为域名或 IP，不含协议与端口")
	c.Require(instance.ValidIP(s.BindAddr), "bind_addr", "应为 IP 地址")
	c.Require(s.BindPort != 0, "bind_port", "必填")
	c.Require(s.SubdomainHost == "" || (instance.ValidDomain(s.SubdomainHost) && !instance.ValidIP(s.SubdomainHost)), "subdomain_host", "应为域名")

	slices.SortFunc(s.AllowPorts, func(a, b PortRange) int { return cmp.Compare(a.Start, b.Start) })
	c.Require(len(s.AllowPorts) <= 500, "allow_ports", "范围过多")
	for i, r := range s.AllowPorts {
		c.Require(r.Start >= 1 && r.End <= 65535 && r.Start <= r.End, "allow_ports", "端口范围无效")
		c.Require(i == 0 || r.Start > s.AllowPorts[i-1].End, "allow_ports", "端口范围重叠")
	}

	o := s.Options
	c.Require(o.ProxyBindAddr == nil || instance.ValidIP(*o.ProxyBindAddr), "options.proxy_bind_addr", "应为 IP 地址")
	c.Range("options.vhost_http_timeout", o.VhostHTTPTimeout, 1, 86400)
	c.Range("options.max_ports_per_client", o.MaxPortsPerClient, 0, 65535)
	c.Range("options.user_conn_timeout", o.UserConnTimeout, 1, 86400)
	c.Range("options.udp_packet_size", o.UDPPacketSize, 1, 65507)
	if t := o.Transport; t != nil {
		c.Range("options.transport.max_pool_count", t.MaxPoolCount, 0, 10000)
		c.Range("options.transport.heartbeat_timeout", t.HeartbeatTimeout, -1, 86400)
	}
	c.LogOptions(o.LogLevel, o.LogMaxDays)
}

// checkPorts 检查自身端口之间、以及与同一节点其他 frps 之间的冲突。
func (m *Module) checkPorts(ctx context.Context, q store.Querier, s server) error {
	var c instance.Checker
	own := s.ReservedPorts()
	for i, a := range own {
		for _, b := range own[:i] {
			if a.Protocol == b.Protocol && a.Port == b.Port && !s.shared(a.Name, b.Name) {
				c.Add(a.Name, "port_conflict", "与 "+b.Name+" 使用了相同端口")
			}
		}
	}
	all, err := queryServers(ctx, q, "WHERE id <> ?", s.ID)
	if err != nil {
		return err
	}
	for _, other := range all {
		i, err := m.Instances.Lookup(ctx, q, other.ID)
		if err != nil {
			return err
		}
		if i.NodeID != s.NodeID {
			continue
		}
		for _, a := range own {
			for _, b := range other.ReservedPorts() {
				if a.Protocol == b.Protocol && a.Port == b.Port && overlap(s.addr(a.Name), other.addr(b.Name)) {
					c.Add(a.Name, "port_conflict", "已被同一节点上的“"+i.Name+"”使用")
				}
			}
		}
	}
	if len(c.Fields) == 0 {
		return nil
	}
	return &apierr.Error{Status: http.StatusConflict, Code: "port_conflict", Message: "监听端口冲突", Fields: c.Fields}
}

// addr 返回端口所在的监听地址。
func (s server) addr(name string) string {
	switch name {
	case "vhost_http_port", "vhost_https_port", "tcpmux_connect_port":
		return s.ProxyBindAddr
	}
	return s.BindAddr
}

// shared 判断 frp 是否允许两个端口相同：vhost 端口可以与 bind_port 共用，前提是监听地址相同。
func (s server) shared(a, b string) bool {
	if s.addr("vhost_http_port") != s.BindAddr {
		return false
	}
	vhost := func(n string) bool { return n == "vhost_http_port" || n == "vhost_https_port" }
	return (vhost(a) && b == "bind_port") || (vhost(a) && vhost(b) && s.VhostHTTPPort == s.BindPort)
}

func overlap(a, b string) bool {
	x, err1 := netip.ParseAddr(a)
	y, err2 := netip.ParseAddr(b)
	return err1 != nil || err2 != nil || x == y || x.IsUnspecified() || y.IsUnspecified()
}

func checkToken(c *instance.Checker, token string) {
	n := utf8.RuneCountInString(token)
	// frp 读取 token 文件时会去掉首尾空白，因此不允许。
	ok := n >= 16 && n <= 256 && strings.TrimSpace(token) == token && !strings.ContainsFunc(token, unicode.IsControl)
	c.Require(ok, "auth_token", "长度为 16 至 256，首尾不能有空格，不能含控制字符")
}

func (m *Module) handleList(w http.ResponseWriter, r *http.Request) error {
	list, instances, err := m.listAll(r.Context())
	if err != nil {
		return err
	}
	counts, err := m.clients.CountByFrps(r.Context(), m.DB)
	if err != nil {
		return err
	}
	items := make([]view, len(list))
	for i, s := range list {
		items[i] = m.view(s, instances[s.ID], counts[s.ID])
	}
	return httpapi.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (m *Module) respond(w http.ResponseWriter, r *http.Request, status int, id string) error {
	ctx := r.Context()
	i, err := m.Instances.Get(ctx, id)
	if err != nil {
		return err
	}
	s, _, err := m.load(ctx, m.DB, id)
	if err != nil {
		return err
	}
	counts, err := m.clients.CountByFrps(ctx, m.DB)
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, status, m.view(s, i, counts[id]))
}

func (m *Module) handleGet(w http.ResponseWriter, r *http.Request) error {
	return m.respond(w, r, http.StatusOK, r.PathValue("id"))
}

func (m *Module) handleCreate(w http.ResponseWriter, r *http.Request) error {
	var in createRequest
	if err := httpapi.ReadJSON(r, &in); err != nil {
		return err
	}
	ctx, committed := instance.WithTransactionEffects(r.Context(), false)
	var id string
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		var err error
		id, err = m.CreateInTx(ctx, tx, in, "")
		return err
	})
	if err != nil {
		return err
	}
	committed()
	return m.respond(w, r, http.StatusCreated, id)
}

// CreateInput is the same request accepted by the normal create endpoint.
type CreateInput = createRequest

// CreateInTx creates the instance using the caller’s transaction.
func (m *Module) CreateInTx(ctx context.Context, tx store.Querier, in CreateInput, initial protocol.DesiredState) (string, error) {
	n, err := instance.NodeFor(ctx, m.Nodes, tx, in.NodeID, kind)
	if err != nil {
		return "", err
	}
	s := server{Server: Server{NodeID: n.ID, BindAddr: "0.0.0.0"}}
	token := ""
	var c instance.Checker
	in.set(&s, &c)
	s.validate(&c)
	if in.AuthToken != nil {
		token = *in.AuthToken
		checkToken(&c, token)
	}
	if err := c.Err(); err != nil {
		return "", err
	}
	if err := m.checkPorts(ctx, tx, s); err != nil {
		return "", err
	}
	if m.tunnels != nil { // 同一节点上可能已有访问端占用了这些端口
		if err := m.tunnels.CheckServerChange(ctx, tx, s.Server); err != nil {
			return "", err
		}
	}
	if token == "" && !instance.IsPreview(ctx) {
		token = newToken()
	}
	i, err := m.Instances.Create(ctx, tx, instance.NewInstance{NodeID: n.ID, Kind: kind, Name: s.Name, Version: in.FRPVersion, InitialState: initial})
	if err != nil {
		return "", err
	}
	s.ID = i.ID
	if err := m.save(ctx, tx, s, m.Secrets.Seal(tokenContext(s.ID), []byte(token))); err != nil {
		return "", err
	}
	return s.ID, m.changed(ctx, tx, s.ID, "frps.create", false)
}

// changed 登记下发并写审计；withClients 时相关 frpc 也重新下发，内容没变的会被自动跳过。
func (m *Module) changed(ctx context.Context, tx store.Querier, id, action string, withClients bool) error {
	if err := m.Instances.RequestDeploy(ctx, tx, id, action); err != nil {
		return err
	}
	if withClients {
		ids, err := m.clients.ClientIDs(ctx, tx, id)
		if err != nil {
			return err
		}
		for _, c := range ids {
			if i, err := m.Instances.Lookup(ctx, tx, c); err != nil || i.Deleting {
				if err != nil {
					return err
				}
				continue
			}
			if err := m.Instances.RequestDeploy(ctx, tx, c, action); err != nil {
				return err
			}
		}
	}
	return m.audit(ctx, tx, action, id)
}

func (m *Module) audit(ctx context.Context, tx store.Querier, action, id string) error {
	if instance.IsPreview(ctx) {
		return nil
	}
	return m.Audit.Record(ctx, tx, auth.AuditEntry{Actor: "admin", Action: action, TargetType: "frps", TargetID: id})
}

// edit 读取一台没有在删除的 frps。
func (m *Module) edit(ctx context.Context, tx store.Querier, id string) (server, error) {
	s, i, err := m.load(ctx, tx, id)
	if err == nil && i.Deleting {
		err = apierr.Conflict("deleting", "frps 正在删除")
	}
	return s, err
}

func (m *Module) handleUpdate(w http.ResponseWriter, r *http.Request) error {
	var in fields
	if err := httpapi.ReadJSON(r, &in); err != nil {
		return err
	}
	if reflect.ValueOf(in).IsZero() {
		return apierr.BadRequest("没有要修改的内容")
	}
	ctx, id := r.Context(), r.PathValue("id")
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		old, err := m.edit(ctx, tx, id)
		if err != nil {
			return err
		}
		next := old
		var c instance.Checker
		in.set(&next, &c)
		next.validate(&c)
		if err := c.Err(); err != nil {
			return err
		}
		if next.Name != old.Name {
			if err := m.Instances.Rename(ctx, tx, id, next.Name); err != nil {
				return err
			}
			old.Name = next.Name
		}
		if reflect.DeepEqual(old, next) { // 名称不在 frp 配置中，不需要下发
			return m.audit(ctx, tx, "frps.update", id)
		}
		if err := m.checkPorts(ctx, tx, next); err != nil {
			return err
		}
		if old.TLSForce != next.TLSForce || !reflect.DeepEqual(old.ReservedPorts(), next.ReservedPorts()) {
			if err := m.clients.CheckServerChange(ctx, tx, next.Server); err != nil {
				return err
			}
		}
		if m.tunnels != nil && (!reflect.DeepEqual(old.ReservedPorts(), next.ReservedPorts()) ||
			!slices.Equal(old.AllowPorts, next.AllowPorts) || old.SubdomainHost != next.SubdomainHost ||
			old.BindAddr != next.BindAddr || old.ProxyBindAddr != next.ProxyBindAddr) {
			if err := m.tunnels.CheckServerChange(ctx, tx, next.Server); err != nil {
				return err
			}
		}
		if err := m.save(ctx, tx, next, nil); err != nil {
			return err
		}
		return m.changed(ctx, tx, id, "frps.update", true)
	})
	if err != nil {
		return err
	}
	return m.respond(w, r, http.StatusOK, id)
}

func (m *Module) handleDelete(w http.ResponseWriter, r *http.Request) error {
	ctx, id := r.Context(), r.PathValue("id")
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if _, _, err := m.load(ctx, tx, id); err != nil {
			return err
		}
		ids, err := m.clients.ClientIDs(ctx, tx, id)
		if err != nil {
			return err
		}
		if len(ids) > 0 {
			return apierr.Conflict("frps_in_use", "仍有 frpc 连接到它")
		}
		if err := m.Instances.Delete(ctx, tx, id); err != nil {
			return err
		}
		return m.audit(ctx, tx, "frps.delete", id)
	})
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusAccepted)
	return nil
}

func (m *Module) handleRotateToken(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		AuthToken *string `json:"auth_token"`
	}
	if err := httpapi.ReadJSON(r, &in); err != nil {
		return err
	}
	token := newToken()
	if in.AuthToken != nil {
		token = *in.AuthToken
		var c instance.Checker
		if checkToken(&c, token); c.Err() != nil {
			return c.Err()
		}
	}
	ctx, id := r.Context(), r.PathValue("id")
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := m.edit(ctx, tx, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE frps_servers SET auth_token_enc = ?, updated_at = ? WHERE id = ?`,
			m.Secrets.Seal(tokenContext(id), []byte(token)), store.Millis(time.Now()), id); err != nil {
			return err
		}
		return m.changed(ctx, tx, id, "frps.rotate_token", true)
	})
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusAccepted)
	return nil
}
