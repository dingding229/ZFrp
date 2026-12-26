package tunnel

import (
	"context"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/frps"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

func isPort(t string) bool         { return t == "tcp" || t == "udp" }
func isDomain(t string) bool       { return t == "http" || t == "https" || t == "tcpmux" }
func isPrivate(t string) bool      { return t == "stcp" || t == "sudp" || t == "xtcp" }
func groupSupported(t string) bool { return t == "tcp" || t == "http" || t == "https" || t == "tcpmux" }
func validPort(n int) bool         { return n >= 1 && n <= 65535 }
func validName(s string) bool      { return strings.TrimSpace(s) != "" && utf8.RuneCountInString(s) <= 64 }
func invalid(field, msg string) error {
	return apierr.Validation(apierr.FieldError{Field: field, Code: "invalid", Message: msg})
}

var labelRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
var headerNameRE = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

var bandwidthRE = regexp.MustCompile(`^\d+(\.\d+)?(KB|MB)$`)

func domainName(s string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), ".")
}
func validDomain(s string) bool {
	if s == "*" {
		return true
	}
	s = strings.TrimPrefix(s, "*.")
	if len(s) > 253 {
		return false
	}
	for p := range strings.SplitSeq(s, ".") {
		if !labelRE.MatchString(p) {
			return false
		}
	}
	return true
}
func checkShape(t *tunnelRow, preflight bool) error {
	if !isPort(t.Type) && !isDomain(t.Type) && !isPrivate(t.Type) {
		return invalid("type", "不是支持的隧道类型")
	}
	if (!preflight || t.Name != "") && !validName(t.Name) {
		return invalid("name", "名称须为 1 至 64 字符且不能全为空白")
	}
	if utf8.RuneCountInString(t.Remark) > 500 {
		return invalid("remark", "备注不能超过 500 字符")
	}
	if t.RemotePort != nil && (!isPort(t.Type) || !validPort(*t.RemotePort)) {
		return invalid("remote_port", "仅 TCP/UDP 支持 1 至 65535 的远程端口")
	}
	if t.LBGroup != "" && !groupSupported(t.Type) {
		return invalid("lb_group", "frp 仅支持 TCP、HTTP、HTTPS、TCPMux 负载均衡组")
	}
	if t.CustomDomains == nil {
		t.CustomDomains = []string{}
	}
	seen := map[string]bool{}
	for i, d := range t.CustomDomains {
		d = domainName(d)
		if !validDomain(d) {
			return invalid("custom_domains", "请输入有效的域名或泛域名（国际化域名使用 Punycode）")
		}
		if seen[d] {
			return invalid("custom_domains", "域名不能重复")
		}
		seen[d] = true
		t.CustomDomains[i] = d
	}
	slices.Sort(t.CustomDomains)
	if t.Subdomain != nil {
		d := strings.ToLower(strings.TrimSpace(*t.Subdomain))
		if d == "" {
			t.Subdomain = nil
		} else if !labelRE.MatchString(d) {
			return invalid("subdomain", "子域名必须是单个有效的 DNS 标签")
		} else {
			t.Subdomain = &d
		}
	}
	if isDomain(t.Type) {
		if t.Subdomain == nil && len(t.CustomDomains) == 0 {
			return invalid("custom_domains", "自定义域名和子域名至少填写一项")
		}
	} else if t.Subdomain != nil || len(t.CustomDomains) > 0 {
		return invalid("custom_domains", "仅 HTTP、HTTPS、TCPMux 支持域名")
	}
	o := t.Options
	if t.Type != "http" && (len(o.Locations) > 0 || o.HostHeaderRewrite != "" || len(t.Secrets.RequestHeaders) > 0 || len(t.Secrets.ResponseHeaders) > 0) {
		return invalid("options", "路径和 HTTP 头设置仅适用于 HTTP")
	}
	if t.Secrets.HTTPPassword != "" && o.HTTPUser == "" {
		return invalid("secrets.http_password", "设置访问口令时必须填写 HTTP 用户名")
	}
	if t.Type != "http" && t.Type != "tcpmux" && (o.HTTPUser != "" || o.RouteByHTTPUser != "" || t.Secrets.HTTPPassword != "") {
		return invalid("options", "HTTP 用户认证仅适用于 HTTP 和 TCPMux")
	}
	if t.LBGroup == "" && t.Secrets.LBGroupKey != "" {
		return invalid("secrets.lb_group_key", "未指定负载均衡组")
	}
	if !isPrivate(t.Type) && t.Secrets.SecretKey != "" {
		return invalid("secrets.secret_key", "仅私有隧道支持访问密钥")
	}
	locs := map[string]bool{}
	for _, p := range o.Locations {
		if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, "?#\r\n") {
			return invalid("options.locations", "路径必须以 / 开头，且不能包含查询或锚点")
		}
		if locs[p] {
			return invalid("options.locations", "路径不能重复")
		}
		locs[p] = true
	}
	if preflight {
		return nil
	}
	if o.BandwidthLimit != "" && !bandwidthRE.MatchString(o.BandwidthLimit) {
		return invalid("options.bandwidth_limit", "带宽限制须使用 KB 或 MB")
	}
	if o.BandwidthLimitMode != "" && o.BandwidthLimitMode != "client" && o.BandwidthLimitMode != "server" {
		return invalid("options.bandwidth_limit_mode", "须为 client 或 server")
	}
	if o.ProxyProtocolVersion != "" && o.ProxyProtocolVersion != "v1" && o.ProxyProtocolVersion != "v2" {
		return invalid("options.proxy_protocol_version", "须为 v1 或 v2")
	}
	if h := o.HealthCheck; h != nil {
		if h.Type != "tcp" && h.Type != "http" || h.Type == "http" && !strings.HasPrefix(h.Path, "/") {
			return invalid("options.health_check", "请选择 TCP 或填写有效路径的 HTTP 健康检查")
		}
		if !positive(h.TimeoutSeconds, h.MaxFailed, h.IntervalSeconds) {
			return invalid("options.health_check", "间隔、超时、失败次数必须为正整数")
		}
	}
	if o.Plugin == nil {
		if t.LocalIP == "" {
			t.LocalIP = "127.0.0.1"
		}
		if t.LocalPort == nil || !validPort(*t.LocalPort) {
			return invalid("local_port", "本地端口须为 1 至 65535，或改用客户端插件")
		}
		if len(t.Secrets.PluginRequestHeaders) > 0 {
			return invalid("secrets.plugin_request_headers", "未指定客户端插件")
		}
		if t.Secrets.PluginPassword != "" {
			return invalid("secrets.plugin_password", "未指定客户端插件")
		}
	} else {
		if t.Type == "udp" || t.Type == "sudp" {
			return invalid("options.plugin", "frp 不支持为 UDP 或 SUDP 代理设置客户端插件")
		}
		if o.HealthCheck != nil {
			return invalid("options.health_check", "frp 不会执行插件代理的健康检查")
		}
		if t.LocalPort != nil || t.LocalIP != "" {
			return invalid("local_port", "使用插件时不能指定本地地址或端口")
		}
		if err := checkPlugin(*o.Plugin, t.Secrets.PluginPassword, t.Secrets.PluginRequestHeaders); err != nil {
			return err
		}
	}
	return nil
}
func positive(vs ...*int) bool {
	for _, v := range vs {
		if v != nil && *v < 1 {
			return false
		}
	}
	return true
}
func checkPlugin(p pluginOptions, password string, headers map[string]string) error {
	o := pluginObject(p, password, headers)
	var allowed, required []string
	switch p.Type {
	case "http_proxy":
		allowed = []string{"httpUser", "httpPassword"}
	case "socks5":
		allowed = []string{"username", "password"}
	case "static_file":
		allowed = []string{"localPath", "stripPrefix", "httpUser", "httpPassword"}
		required = []string{"localPath"}
	case "unix_domain_socket":
		allowed = []string{"unixPath"}
		required = allowed
	case "http2https", "http2http":
		allowed = []string{"localAddr", "hostHeaderRewrite", "requestHeaders"}
		required = []string{"localAddr"}
	case "https2http", "https2https":
		allowed = []string{"localAddr", "hostHeaderRewrite", "requestHeaders", "enableHTTP2", "crtPath", "keyPath"}
		required = []string{"localAddr"}
	case "tls2raw":
		allowed = []string{"localAddr", "crtPath", "keyPath"}
		required = []string{"localAddr"}
	default:
		return invalid("options.plugin.type", "不支持的客户端插件")
	}
	if (p.CRTPath == "") != (p.KeyPath == "") {
		return invalid("options.plugin", "证书和私钥必须同时填写，或同时留空使用 frp 自签名证书")
	}
	if password != "" && p.Username == "" {
		return invalid("secrets.plugin_password", "设置插件口令时必须填写用户名")
	}
	if password != "" && p.Type != "http_proxy" && p.Type != "socks5" && p.Type != "static_file" {
		return invalid("secrets.plugin_password", "该插件不支持口令")
	}
	for k := range o {
		if k != "type" && !slices.Contains(allowed, k) {
			return invalid("options.plugin", "包含该插件不支持的选项")
		}
	}
	for _, k := range required {
		if _, ok := o[k]; !ok {
			return invalid("options.plugin", "缺少该插件的必要选项")
		}
	}
	return nil
}

type conflict struct {
	Field    string  `json:"field"`
	Code     string  `json:"code"`
	Message  string  `json:"message"`
	TunnelID *string `json:"tunnel_id"`
}

func issue(field, code, msg, id string) conflict {
	v := conflict{Field: field, Code: code, Message: msg}
	if id != "" {
		v.TunnelID = &id
	}
	return v
}
func conflictError(cs []conflict) error {
	primary := cs[0]
	for _, c := range cs {
		if c.Code != "lb_group_mismatch" {
			primary = c
			break
		}
	}
	e := apierr.Conflict(primary.Code, primary.Message)
	for _, c := range cs {
		field := c.Field
		if c.Code == "lb_group_mismatch" && c.TunnelID != nil {
			field = *c.TunnelID
		}
		e.Fields = append(e.Fields, apierr.FieldError{Field: field, Code: c.Code, Message: c.Message})
	}
	return e
}
func configuredDomainPort(s frps.Server, t string) int {
	switch t {
	case "http":
		return s.VhostHTTPPort
	case "https":
		return s.VhostHTTPSPort
	case "tcpmux":
		return s.TCPMuxConnectPort
	}
	return 0
}
func serverPortIssue(s frps.Server, typ string, port int) (conflict, bool) {
	for _, r := range s.ReservedPorts() {
		if r.Port == port && r.Protocol == typ {
			return issue("remote_port", "port_reserved", "端口已被 frps 自身使用（"+r.Name+"）", ""), true
		}
	}
	if len(s.AllowPorts) == 0 {
		return conflict{}, false
	}
	for _, r := range s.AllowPorts {
		if port >= r.Start && port <= r.End {
			return conflict{}, false
		}
	}
	return issue("remote_port", "port_not_allowed", "端口不在 frps 的允许范围内", ""), true
}
func serverIssues(s frps.Server, t tunnelRow) []conflict {
	var out []conflict
	if t.RemotePort != nil {
		if c, b := serverPortIssue(s, t.Type, *t.RemotePort); b {
			out = append(out, c)
		}
	}
	if !isDomain(t.Type) {
		return out
	}
	if configuredDomainPort(s, t.Type) == 0 {
		out = append(out, issue("type", "feature_disabled", "frps 未开启此类型的监听端口", ""))
	}
	host := domainName(s.SubdomainHost)
	if t.Subdomain != nil && host == "" {
		out = append(out, issue("subdomain", "feature_disabled", "frps 未启用子域名功能", ""))
	}
	for _, d := range t.CustomDomains {
		if host != "" && strings.HasSuffix(d, "."+host) {
			out = append(out, issue("custom_domains", "domain_not_allowed", "frps 的子域名范围不能作为自定义域名", ""))
			break
		}
	}
	return out
}

type routeKey struct{ domain, location, user string }

func effectiveRoutes(s frps.Server, t tunnelRow) map[routeKey]bool {
	domains := slices.Clone(t.CustomDomains)
	if t.Subdomain != nil && s.SubdomainHost != "" {
		domains = append(domains, *t.Subdomain+"."+domainName(s.SubdomainHost))
	}
	locs := t.Options.Locations
	if len(locs) == 0 {
		locs = []string{""}
	}
	out := map[routeKey]bool{}
	for _, d := range domains {
		for _, l := range locs {
			out[routeKey{d, l, t.Options.RouteByHTTPUser}] = true
		}
	}
	return out
}
func intersect(a, b map[routeKey]bool) bool {
	for k := range a {
		if b[k] {
			return true
		}
		if k.location == "/" {
			k.location = ""
			if b[k] {
				return true
			}
		} else if k.location == "" {
			k.location = "/"
			if b[k] {
				return true
			}
		}
	}
	return false
}

// analyze runs on the same immediate write transaction as the eventual mutation.
// The partial unique index is a second guard for ungrouped remote ports.
type conflictChecks struct{ keys, options bool }

func (m *Module) analyze(s frps.Server, t tunnelRow, others []tunnelRow, blockedPorts map[int]conflict, checks conflictChecks, originalGroup string) ([]conflict, *int, error) {
	out := append([]conflict{}, serverIssues(s, t)...)
	groupIssue := func(code, msg, id string) conflict {
		if originalGroup != "" && originalGroup == t.LBGroup {
			code = "lb_group_mismatch"
		}
		return issue("lb_group", code, msg, id)
	}

	routes := effectiveRoutes(s, t)
	if t.LBGroup != "" && isDomain(t.Type) && len(routes) != 1 {
		out = append(out, issue("lb_group", "domain_conflict", "域名负载均衡组只支持一个域名和路径组合", ""))
	}
	taken := map[int]bool{}
	for port := range blockedPorts {
		taken[port] = true
	}
	if t.RemotePort != nil {
		if c, ok := blockedPorts[*t.RemotePort]; ok {
			out = append(out, c)
		}
	}

	var groupPort *int
	for _, other := range others {
		if other.ID == t.ID {
			continue
		}
		if other.FrpcID == t.FrpcID && t.Name != "" && other.Name == t.Name {
			out = append(out, issue("name", "name_conflict", "此 frpc 已有同名隧道", other.ID))
		}
		sameGroup := t.LBGroup != "" && t.LBGroup == other.LBGroup
		if other.Type != t.Type {
			if sameGroup {
				code := "domain_conflict"
				if isPort(t.Type) {
					code = "port_conflict"
				}
				out = append(out, issue("lb_group", code, "同一负载均衡组的隧道类型必须一致", other.ID))
			}
			continue
		}

		sameKey := sameGroup
		if checks.keys && sameGroup {
			if err := m.open(&other); err != nil {
				return nil, nil, err
			}
			sameKey = other.Secrets.LBGroupKey == t.Secrets.LBGroupKey
		}
		if isPort(t.Type) && other.RemotePort != nil {
			p := *other.RemotePort
			if sameGroup {
				if groupPort == nil {
					groupPort = other.RemotePort
				}
				if !sameKey || *groupPort != p || t.RemotePort != nil && *t.RemotePort != p {
					out = append(out, groupIssue("port_conflict", "同一负载均衡组的端口及组密钥必须一致", other.ID))
				}
			}
			if !sameKey {
				taken[p] = true
				if !sameGroup && t.RemotePort != nil && *t.RemotePort == p {
					out = append(out, issue("remote_port", "port_conflict", "远程端口已被其他隧道使用", other.ID))
				}
			}
		} else if isDomain(t.Type) {
			otherRoutes := effectiveRoutes(s, other)
			if sameGroup {
				sameAuth := (!checks.options || t.Options.HTTPUser == other.Options.HTTPUser) && (!checks.keys || t.Secrets.HTTPPassword == other.Secrets.HTTPPassword)
				sameHTTP := t.Type != "http" || (!checks.options || t.Options.HostHeaderRewrite == other.Options.HostHeaderRewrite) && (!checks.keys || maps.Equal(t.Secrets.RequestHeaders, other.Secrets.RequestHeaders) && maps.Equal(t.Secrets.ResponseHeaders, other.Secrets.ResponseHeaders))
				if !sameKey || !sameAuth || !sameHTTP || !maps.Equal(routes, otherRoutes) {
					out = append(out, groupIssue("domain_conflict", "同组的域名、路径、认证、头设置及组密钥必须一致", other.ID))
				}
			} else if intersect(routes, otherRoutes) {
				out = append(out, issue("custom_domains", "domain_conflict", "域名与路径或路由用户组合已被其他隧道使用", other.ID))
			}
		}
	}
	var suggestion *int
	if isPort(t.Type) {
		if groupPort != nil {
			if _, bad := serverPortIssue(s, t.Type, *groupPort); !bad && !taken[*groupPort] {
				suggestion = groupPort
			}
		} else {
			// Mark exclusions once, then scan only the allowed intervals.
			for _, r := range s.ReservedPorts() {
				if r.Protocol == t.Type {
					taken[r.Port] = true
				}
			}
			ranges := s.AllowPorts
			if len(ranges) == 0 {
				ranges = []frps.PortRange{{Start: 1024, End: 65535}}
			}
			for _, r := range ranges {
				for p := max(1, r.Start); p <= min(65535, r.End); p++ {
					if !taken[p] {
						suggestion = &p
						break
					}
				}
				if suggestion != nil {
					break
				}
			}
		}
		if t.RemotePort == nil && suggestion == nil && len(out) == 0 {
			out = append(out, issue("remote_port", "port_conflict", "没有可用的远程端口", ""))
		}
	}
	return out, suggestion, nil
}

// CheckServerChange validates the proposed server state before frps commits it.
func (m *Module) CheckServerChange(ctx context.Context, q store.Querier, proposed frps.Server) error {
	ts, err := readRows(ctx, q, scanTunnel, tunnelSelect+` WHERE frps_id=? ORDER BY id`, proposed.ID)
	if err != nil {
		return err
	}
	e := apierr.Conflict("tunnels_affected", "frps 设置与现有隧道冲突")
	visitors, err := m.localVisitorSockets(ctx, q, proposed.NodeID)
	if err != nil {
		return err
	}
	peers, err := m.peerServerSockets(ctx, q, proposed)
	if err != nil {
		return err
	}
	for _, r := range proposed.ReservedPorts() {
		ip := serverOwnSocket(proposed, r)
		for _, v := range visitors {
			if r.Protocol == v.protocol && r.Port == v.port && bindOverlap(v.ip, ip) {
				e.Fields = append(e.Fields, apierr.FieldError{Field: v.id, Code: "port_reserved", Message: "修改后 frps 自身端口与本机访问端冲突"})
			}
		}
		for _, v := range peers {
			if !v.reserved && r.Protocol == v.protocol && r.Port == v.port && bindOverlap(v.ip, ip) {
				e.Fields = append(e.Fields, apierr.FieldError{Field: v.id, Code: "port_reserved", Message: "修改后 frps 自身端口与同节点另一台 frps 上的隧道冲突"})
			}
		}
	}
	blocked := map[string]map[int]conflict{"tcp": blockedFromSockets(proposed, "tcp", visitors, peers), "udp": blockedFromSockets(proposed, "udp", visitors, peers)}
	for _, t := range ts {
		for _, c := range serverIssues(proposed, t) {
			e.Fields = append(e.Fields, apierr.FieldError{Field: t.ID, Code: c.Code, Message: c.Message})
		}
		if t.RemotePort != nil {
			if c, ok := blocked[t.Type][*t.RemotePort]; ok {
				e.Fields = append(e.Fields, apierr.FieldError{Field: t.ID, Code: c.Code, Message: c.Message})
			}
		}
	}

	for i, t := range ts {
		if !isDomain(t.Type) {
			continue
		}
		a := effectiveRoutes(proposed, t)
		for _, u := range ts[:i] {
			if t.Type != u.Type {
				continue
			}
			b := effectiveRoutes(proposed, u)
			if t.LBGroup != "" && t.LBGroup == u.LBGroup {
				if maps.Equal(a, b) {
					continue
				}
			} else if !intersect(a, b) {
				continue
			}
			for _, affected := range []string{t.ID, u.ID} {
				e.Fields = append(e.Fields, apierr.FieldError{Field: affected, Code: "domain_conflict", Message: "调整后域名路由或负载均衡组冲突"})
			}
		}
	}
	if len(e.Fields) > 0 {
		return e
	}
	return nil
}

func bindIP(s string) (netip.Addr, error) {
	if s == "localhost" || s == "" {
		s = "127.0.0.1"
	}
	ip, err := netip.ParseAddr(s)
	if err != nil {
		return ip, invalid("bind_addr", "请输入 IP 地址或 localhost")
	}
	return ip.Unmap(), nil
}
func bindOverlap(a, b netip.Addr) bool {
	// An IPv6 unspecified listener may also accept IPv4 on dual-stack hosts.
	return a == b || a.IsUnspecified() && (a.Is6() || b.Is4()) || b.IsUnspecified() && (b.Is6() || a.Is4())
}
