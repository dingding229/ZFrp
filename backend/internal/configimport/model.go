package configimport

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dingding229/ZFrp/backend/internal/frps"
	"github.com/dingding229/ZFrp/backend/internal/instance"
)

type selection struct {
	Index      *int    `json:"index"`
	Name       *string `json:"name,omitempty"`
	RemotePort *int    `json:"remote_port,omitempty"`
	BindPort   *int    `json:"bind_port,omitempty"`
}
type request struct {
	Content    string       `json:"content"`
	Format     string       `json:"format,omitempty"`
	Kind       string       `json:"kind,omitempty"`
	NodeID     string       `json:"node_id,omitempty"`
	FrpsID     string       `json:"frps_id,omitempty"`
	PublicHost string       `json:"public_host,omitempty"`
	Name       string       `json:"name,omitempty"`
	BindPort   *int         `json:"bind_port,omitempty"`
	Tunnels    *[]selection `json:"tunnels,omitempty"`
}
type issue struct {
	Severity string `json:"severity"`
	Code     string `json:"code"`
	Field    string `json:"field,omitempty"`
	Index    *int   `json:"index,omitempty"`
	Line     int    `json:"line,omitempty"`
	Message  string `json:"message"`
}
type entry struct {
	Index       int      `json:"index"`
	Kind        string   `json:"kind"`
	Fields      object   `json:"fields"`
	SecretsSet  []string `json:"secrets_set,omitempty"`
	Importable  bool     `json:"importable"`
	TargetName  string   `json:"target_name,omitempty"`
	TargetType  string   `json:"target_type,omitempty"`
	sourceName  string
	credentials object
	path        string
}
type candidate struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	PublicHost string `json:"public_host"`
	Port       int    `json:"port"`
}
type endpointPreview struct {
	Host string `json:"host,omitempty"`
	Port int    `json:"port,omitempty"`
}

type instancePreview struct {
	Fields       object           `json:"fields"`
	SourceServer *endpointPreview `json:"source_server,omitempty"`
}

type preview struct {
	Kind            string           `json:"kind,omitempty"`
	Format          string           `json:"format,omitempty"`
	Instance        *instancePreview `json:"instance,omitempty"`
	Tunnels         []*entry         `json:"tunnels"`
	FrpsCandidates  []candidate      `json:"frps_candidates,omitempty"`
	SuggestedFrpsID string           `json:"suggested_frps_id,omitempty"`
	SecretsSet      []string         `json:"secrets_set,omitempty"`
	Issues          []issue          `json:"issues"`
	CanConfirm      bool             `json:"can_confirm"`
	token, host     string
	port            int
	lines           map[string]int
	unsafe          bool
	truncated       bool
}

func (p *preview) add(severity, code, path, msg string, e *entry) {
	if len(p.Issues) >= 1024 {
		p.truncated = true
		return
	}
	x := issue{Severity: severity, Code: code, Field: path, Message: msg, Line: p.lines[path]}
	if e != nil {
		x.Index = &e.Index
		if x.Line == 0 {
			x.Line = p.lines[e.path]
		}
	}
	p.Issues = append(p.Issues, x)
}
func (p *preview) blocked() bool {
	if p.truncated {
		return true
	}
	for _, i := range p.Issues {
		if i.Severity == "error" || i.Severity == "conflict" {
			return true
		}
	}
	return false
}

func interpret(in request) *preview {
	p := &preview{Issues: []issue{}, Tunnels: []*entry{}, Format: in.Format}
	if p.Format == "" || p.Format == "auto" {
		p.Format = guessFormat(strings.TrimPrefix(in.Content, "\ufeff"))
	}
	if p.Format != "" && !slices.Contains([]string{"json", "yaml", "toml", "ini"}, p.Format) {
		p.Format = ""
		p.add("error", "invalid_format", "format", "请选择支持的配置格式", nil)
		return p
	}
	raw, lines, err := parse(in.Content, p.Format, in.Kind)
	p.lines = lines
	if err != nil {
		e := err.(problem)
		messages := map[string]string{"invalid_syntax": "配置无法解析", "duplicate_field": "配置含重复字段", "template_unsupported": "不支持模板，需手动处理", "yaml_alias_unsupported": "不支持 YAML 锚点或别名", "complexity_limit": "配置嵌套过深或过于复杂", "entry_limit": "代理和访问端总数超过限制", "toml_structure_limit": fmt.Sprintf("TOML 键和表头合计不得超过 %d，结构节点不得超过 %d", maxTOMLStatements, maxTOMLNodes), "invalid_format": "无法识别配置格式"}
		p.Issues = append(p.Issues, issue{Severity: "error", Code: e.code, Line: e.line, Message: messages[e.code]})
		return p
	}
	aliases := p.Format == "ini"
	server := hasAny(raw, "httpPlugins", "bindPort", "bindAddr", "kcpBindPort", "quicBindPort", "vhostHTTPPort", "vhostHTTPSPort", "subDomainHost", "bind_port", "bind_addr", "kcp_bind_port", "quic_bind_port", "vhost_http_port", "vhost_https_port", "subdomain_host")
	client := hasAny(raw, "serverAddr", "serverPort", "proxies", "visitors", "user", "server_addr", "server_port")
	switch {
	case server && client:
		p.add("error", "ambiguous_kind", "kind", "同时发现 frps 和 frpc 的顶层字段", nil)
		return p
	case in.Kind != "" && in.Kind != "auto":
		if (in.Kind != "frps" && in.Kind != "frpc") || (server && in.Kind != "frps") || (client && in.Kind != "frpc") {
			p.add("error", "invalid_kind", "kind", "配置和指定的类型不一致", nil)
			return p
		}
		p.Kind = in.Kind
	case server:
		p.Kind = "frps"
	case client:
		p.Kind = "frpc"
	default:
		p.add("error", "kind_required", "kind", "请明确选择 frps 或 frpc", nil)
		return p
	}
	p.Instance = &instancePreview{Fields: object{}}
	p.add("warning", "start_manually", "", "实例默认停止；请先停掉旧 frp，再手动启动导入的实例", nil)
	c := cursor{p: p, out: p.Instance.Fields, ini: aliases}
	if p.Kind == "frps" {
		c.frps(raw, in)
	} else {
		c.frpc(raw, in)
	}
	return p
}
func hasAny(m object, keys ...string) bool {
	for _, k := range keys {
		if _, ok := m[k]; ok {
			return true
		}
	}
	return false
}

type cursor struct {
	p    *preview
	e    *entry
	out  object
	path string
	ini  bool
}

// copyFields accepts only explicit fields and exact scalar types. Legacy
// values are coerced only when the corresponding allowlisted field is typed.
func (c cursor) copyFields(src object, specs string) {
	for _, rule := range strings.Fields(specs) {
		parts := strings.Split(rule, ":")
		key, to, typ := parts[0], parts[1], parts[2]
		raw, ok := src[key]
		if !ok {
			continue
		}
		delete(src, key)
		v, ok := convert(raw, typ, c.ini)
		if !ok {
			c.invalid(key, "字段值类型不正确")
			continue
		}
		put(c.out, to, v)
	}
}
func (c cursor) invalid(k, msg string) {
	severity := "error"
	if c.e != nil {
		severity = "unsupported"
	}
	c.p.add(severity, "invalid_value", joinPath(c.path, k), msg, c.e)
	if c.e != nil {
		c.e.Importable = false
	}
}
func (c cursor) warn(code, key, msg string) {
	c.p.add("warning", code, joinPath(c.path, key), msg, c.e)
}
func (c cursor) inside(src object, key, spec string) {
	v, ok := src[key]
	if !ok {
		return
	}
	delete(src, key)
	o, ok := v.(object)
	if !ok {
		c.invalid(key, "需要键值对象")
		return
	}
	sub := c
	sub.path = joinPath(c.path, key)
	sub.copyFields(o, spec)
	sub.unsupported(o)
}
func (c cursor) unsupported(src object) {
	for _, k := range slices.Sorted(maps.Keys(src)) {
		path := joinPath(c.path, safeKey(k))
		c.p.add("unsupported", "unsupported_field", path, "此字段不导入，需手动处理；不会读取引用的文件或执行命令", c.e)
		if hasSensitive(k, src[k]) {
			if c.e == nil {
				c.p.SecretsSet = append(c.p.SecretsSet, path)
			} else {
				c.e.SecretsSet = append(c.e.SecretsSet, path)
			}
		}
	}
}
func safeKey(k string) string {
	if k == "" || len(k) > 64 {
		return "[未知字段]"
	}
	for _, r := range k {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return "[未知字段]"
		}
	}
	return k
}
func sensitiveKey(k string) bool {
	t := strings.ToLower(k)
	return strings.Contains(t, "password") || strings.Contains(t, "token") || strings.Contains(t, "secret") || strings.Contains(t, "pwd") || strings.Contains(t, "key")
}
func hasSensitive(k string, v any) bool {
	if v == nil || v == "" {
		return false
	}
	if sensitiveKey(k) {
		return true
	}
	switch a := v.(type) {
	case object:
		for k, x := range a {
			if hasSensitive(k, x) {
				return true
			}
		}
	case []any:
		for _, x := range a {
			if hasSensitive("", x) {
				return true
			}
		}
	}
	return false
}
func put(m object, path string, value any) {
	k, rest, ok := strings.Cut(path, ".")
	if !ok {
		m[k] = value
		return
	}
	o, _ := m[k].(object)
	if o == nil {
		o = object{}
		m[k] = o
	}
	put(o, rest, value)
}
func convert(raw any, typ string, ini bool) (any, bool) {
	switch typ {
	case "s":
		v, ok := raw.(string)
		return v, ok && len(v) <= 4096
	case "i":
		switch n := raw.(type) {
		case json.Number:
			v, err := strconv.Atoi(string(n))
			return v, err == nil
		case int:
			return n, true
		case int64:
			return int(n), int64(int(n)) == n
		case string:
			if ini {
				v, err := strconv.Atoi(n)
				return v, err == nil
			}
		}
	case "b":
		if b, ok := raw.(bool); ok {
			return b, true
		}
		if s, ok := raw.(string); ok && ini {
			return legacyBool(s)
		}
	case "l":
		if s, ok := raw.(string); ok && ini {
			a := []string{}
			for x := range strings.SplitSeq(s, ",") {
				if x = strings.TrimSpace(x); x != "" {
					a = append(a, x)
				}
				if len(a) > maxEntries {
					return nil, false
				}
			}
			return a, true
		}
		if a, ok := raw.([]any); ok && len(a) <= maxEntries {
			out := []string{}
			for _, v := range a {
				s, ok := convert(v, "s", false)
				if !ok {
					return nil, false
				}
				out = append(out, s.(string))
			}
			return out, true
		}
	}
	return nil, false
}
func (c cursor) token(src object) string {
	key := "token"
	if c.ini {
		if v, ok := src["authentication_method"]; ok {
			delete(src, "authentication_method")
			if v != "token" {
				c.warn("auth_method_changed", "authentication_method", "面板使用 token 认证")
			}
		}
	} else {
		auth, ok := src["auth"]
		if !ok {
			return ""
		}
		delete(src, "auth")
		o, ok := auth.(object)
		if !ok {
			c.invalid("auth", "需要键值对象")
			return ""
		}
		src = o
		c.path = "auth"
		if v, ok := src["method"]; ok {
			delete(src, "method")
			if v != "token" {
				c.warn("auth_method_changed", "method", "面板使用 token 认证")
			}
		}
		defer c.unsupported(src)
	}
	v, ok := src[key]
	if !ok {
		return ""
	}
	delete(src, key)
	token, ok := v.(string)
	if !ok {
		c.invalid(key, "token 必须是字符串")
		return ""
	}
	if token != "" {
		c.p.SecretsSet = append(c.p.SecretsSet, joinPath(c.path, key))
	}
	return token
}
func importableToken(token string) bool {
	n := utf8.RuneCountInString(token)
	return n >= 16 && n <= 256 && strings.TrimSpace(token) == token && !strings.ContainsFunc(token, unicode.IsControl)
}
func (c cursor) frps(src object, in request) {
	c.out["bind_addr"] = "0.0.0.0"
	c.out["bind_port"] = 7000
	c.out["name"] = "frps"
	if in.Name != "" {
		c.out["name"] = in.Name
	}
	if in.PublicHost != "" {
		c.out["public_host"] = in.PublicHost
	}
	c.p.token = c.token(src)
	if !importableToken(c.p.token) {
		c.p.token = ""
		c.warn("token_replaced", "auth.token", "未提供符合面板要求的 token；将生成新 token，其他 frpc 均须更新")
	}
	if c.ini {
		if plugins, ok := src["httpPlugins"]; ok {
			delete(src, "httpPlugins")
			c.p.add("unsupported", "http_plugins_unsupported", "httpPlugins", "旧 INI [plugin.*] HTTP 插件不导入，也不会执行", nil)
			if hasSensitive("", plugins) {
				c.p.SecretsSet = append(c.p.SecretsSet, "httpPlugins")
			}
		}
		c.copyFields(src, "bind_addr:bind_addr:s bind_port:bind_port:i kcp_bind_port:kcp_bind_port:i quic_bind_port:quic_bind_port:i vhost_http_port:vhost_http_port:i vhost_https_port:vhost_https_port:i tcpmux_httpconnect_port:tcpmux_connect_port:i subdomain_host:subdomain_host:s proxy_bind_addr:options.proxy_bind_addr:s vhost_http_timeout:options.vhost_http_timeout:i tcpmux_passthrough:options.tcpmux_passthrough:b max_ports_per_client:options.max_ports_per_client:i user_conn_timeout:options.user_conn_timeout:i udp_packet_size:options.udp_packet_size:i detailed_errors_to_client:options.detailed_errors_to_client:b log_level:options.log_level:s log_max_days:options.log_max_days:i tcp_mux:options.transport.tcp_mux:b max_pool_count:options.transport.max_pool_count:i heartbeat_timeout:options.transport.heartbeat_timeout:i tls_only:options.transport.tls_force:b")
		if raw, ok := src["allow_ports"]; ok {
			delete(src, "allow_ports")
			a := []any{}
			for part := range strings.SplitSeq(raw.(string), ",") {
				p, q, ok := strings.Cut(strings.TrimSpace(part), "-")
				if ok {
					a = append(a, object{"start": strings.TrimSpace(p), "end": strings.TrimSpace(q)})
				} else if p != "" {
					a = append(a, object{"single": p})
				}
				if len(a) > maxEntries {
					break
				}
			}
			c.ports(a, "allow_ports")
		}
	} else {
		c.copyFields(src, "bindAddr:bind_addr:s bindPort:bind_port:i kcpBindPort:kcp_bind_port:i quicBindPort:quic_bind_port:i vhostHTTPPort:vhost_http_port:i vhostHTTPSPort:vhost_https_port:i tcpmuxHTTPConnectPort:tcpmux_connect_port:i subDomainHost:subdomain_host:s proxyBindAddr:options.proxy_bind_addr:s vhostHTTPTimeout:options.vhost_http_timeout:i tcpmuxPassthrough:options.tcpmux_passthrough:b maxPortsPerClient:options.max_ports_per_client:i userConnTimeout:options.user_conn_timeout:i udpPacketSize:options.udp_packet_size:i detailedErrorsToClient:options.detailed_errors_to_client:b")
		c.inside(src, "log", "level:options.log_level:s maxDays:options.log_max_days:i")
		c.transport(src, "tcpMux:options.transport.tcp_mux:b maxPoolCount:options.transport.max_pool_count:i heartbeatTimeout:options.transport.heartbeat_timeout:i", "force:options.transport.tls_force:b")
		if raw, ok := src["allowPorts"]; ok {
			delete(src, "allowPorts")
			c.ports(raw, "allowPorts")
		}
	}
	for _, k := range []string{"kcp_bind_port", "quic_bind_port", "vhost_http_port", "vhost_https_port", "tcpmux_connect_port"} {
		if c.out[k] == 0 {
			c.out[k] = nil
		}
	}
	if in.BindPort != nil {
		c.out["bind_port"] = *in.BindPort
	}
	c.unsupported(src)
}
func (c cursor) transport(src object, rules, tls string) {
	v, ok := src["transport"]
	if !ok {
		return
	}
	delete(src, "transport")
	m, ok := v.(object)
	if !ok {
		c.invalid("transport", "需要键值对象")
		return
	}
	sub := c
	sub.path = joinPath(c.path, "transport")
	sub.copyFields(m, rules)
	if tls != "" {
		sub.inside(m, "tls", tls)
	}
	sub.unsupported(m)
}
func (c cursor) ports(raw any, key string) {
	a, ok := raw.([]any)
	if !ok || len(a) > maxEntries {
		c.invalid(key, "允许端口范围格式错误或条目过多")
		return
	}
	out := make([]frps.PortRange, 0, len(a))
	for _, v := range a {
		m, ok := v.(object)
		if !ok {
			c.invalid(key, "需要单一端口或端口范围")
			return
		}
		lo, hi := m["start"], m["end"]
		if x, exists := m["single"]; exists {
			lo, hi = x, x
			delete(m, "single")
		}
		delete(m, "start")
		delete(m, "end")
		l, lok := convert(lo, "i", c.ini)
		h, hok := convert(hi, "i", c.ini)
		if !lok || !hok {
			c.invalid(key, "端口范围必须为整数")
			return
		}
		out = append(out, frps.PortRange{Start: l.(int), End: h.(int)})
		c.unsupported(m)
	}
	c.out["allow_ports"] = out
}

func (c cursor) frpc(src object, in request) {
	c.p.token = c.token(src)
	endpoint := object{}
	ep := c
	ep.out = endpoint
	if c.ini {
		ep.copyFields(src, "server_addr:host:s server_port:port:i")
		c.copyFields(src, "protocol:transport_protocol:s dns_server:options.dns_server:s nat_hole_stun_server:options.nat_hole_stun_server:s pool_count:options.transport.pool_count:i dial_server_timeout:options.transport.dial_server_timeout:i heartbeat_interval:options.transport.heartbeat_interval:i heartbeat_timeout:options.transport.heartbeat_timeout:i log_level:options.log_level:s log_max_days:options.log_max_days:i")
	} else {
		ep.copyFields(src, "serverAddr:host:s serverPort:port:i")
		c.copyFields(src, "dnsServer:options.dns_server:s natHoleStunServer:options.nat_hole_stun_server:s")
		c.inside(src, "log", "level:options.log_level:s maxDays:options.log_max_days:i")
		c.transport(src, "protocol:transport_protocol:s poolCount:options.transport.pool_count:i dialServerTimeout:options.transport.dial_server_timeout:i heartbeatInterval:options.transport.heartbeat_interval:i heartbeatTimeout:options.transport.heartbeat_timeout:i", "")
	}
	if h, ok := endpoint["host"].(string); ok && h != "" {
		if instance.ValidHost(h) {
			c.p.host = h
		} else {
			c.invalid("serverAddr", "需要不含协议或端口的地址")
		}
	}
	c.p.port = 7000
	if port, ok := endpoint["port"].(int); ok {
		c.p.port = port
	}
	if c.p.port < 1 || c.p.port > 65535 {
		c.invalid("serverPort", "端口须为 1 至 65535")
	}
	c.p.Instance.SourceServer = &endpointPreview{Host: c.p.host}
	if c.p.port >= 1 && c.p.port <= 65535 {
		c.p.Instance.SourceServer.Port = c.p.port
	}
	if c.out["transport_protocol"] == nil {
		c.out["transport_protocol"] = "tcp"
	}
	if in.Name != "" {
		c.out["name"] = in.Name
	}
	if v, ok := src["user"]; ok {
		delete(src, "user")
		if v != "" {
			c.warn("proxy_prefix_changed", "user", "面板不保留 user 前缀；实际代理名会变化")
		}
	}
	if in.PublicHost != "" || in.BindPort != nil {
		c.invalid("public_host", "仅 frps 可指定 public_host 或 bind_port")
	}
	var starts []string
	if raw, ok := src["start"]; ok {
		delete(src, "start")
		if v, ok := convert(raw, "l", c.ini); ok {
			starts = v.([]string)
		} else {
			c.invalid("start", "需要代理名称列表")
		}
	}
	for _, group := range []string{"proxies", "visitors"} {
		raw, ok := src[group]
		if !ok {
			continue
		}
		delete(src, group)
		list, ok := raw.([]any)
		if !ok {
			c.invalid(group, "需要配置列表")
			continue
		}
		if len(c.p.Tunnels)+len(list) > maxEntries {
			c.p.add("error", "entry_limit", group, "代理和访问端总数超过 256", nil)
			c.p.unsafe = true
			break
		}
		for i, x := range list {
			e := &entry{Index: len(c.p.Tunnels), Kind: "proxy", Fields: object{}, Importable: true, path: entryPath(group, i), credentials: object{}}
			if group == "visitors" {
				e.Kind = "visitor"
			}
			c.p.Tunnels = append(c.p.Tunnels, e)
			sub := cursor{p: c.p, e: e, out: e.Fields, path: e.path, ini: c.ini}
			m, ok := x.(object)
			if !ok {
				sub.invalid("", "需要键值对象")
				continue
			}
			sub.entry(m, starts)
		}
	}
	c.unsupported(src)
}

func (c cursor) entry(src object, starts []string) {
	c.out["enabled"] = true
	c.copyFields(src, "name:name:s type:type:s enabled:enabled:b")
	name, _ := c.out["name"].(string)
	c.e.sourceName = name
	if c.ini && strings.HasPrefix(name, "range:") {
		c.e.Importable = false
		c.p.add("unsupported", "ini_range_unsupported", c.path, "旧 INI 范围段需手动拆分，未展开范围", c.e)
	}
	if c.out["type"] == nil {
		c.out["type"] = "tcp"
	}
	t, _ := c.out["type"].(string)
	if !slices.Contains([]string{"tcp", "udp", "http", "https", "tcpmux", "stcp", "sudp", "xtcp"}, t) {
		delete(c.out, "type")
		c.invalid("type", "不支持的代理类型")
	}
	if len(starts) > 0 && !slices.Contains(starts, name) {
		c.out["enabled"] = false
	}
	if v, ok := src["plugin"]; ok && v != "" {
		c.e.Importable = false
		c.p.add("unsupported", "plugin_unsupported", joinPath(c.path, "plugin"), "使用插件的代理或访问端需手动配置，不读取相关文件", c.e)
		if hasSensitive("plugin", v) {
			c.e.SecretsSet = append(c.e.SecretsSet, "plugin")
		}
		delete(src, "plugin")
	}
	if c.e.Kind == "visitor" {
		if !slices.Contains([]string{"stcp", "sudp", "xtcp"}, t) {
			c.invalid("type", "访问端仅支持 STCP、SUDP、XTCP")
		}
		c.out["bind_addr"] = "127.0.0.1"
		if c.ini {
			delete(src, "role")
			c.copyFields(src, "bind_addr:bind_addr:s bind_port:bind_port:i server_name:server_name:s protocol:options.protocol:s keep_tunnel_open:options.keep_tunnel_open:b max_retries_an_hour:options.max_retries_an_hour:i min_retry_interval:options.min_retry_interval:i use_encryption:options.use_encryption:b use_compression:options.use_compression:b")
			c.readSecret(src, "sk", "secret_key")
		} else {
			c.copyFields(src, "bindAddr:bind_addr:s bindPort:bind_port:i serverName:server_name:s protocol:options.protocol:s keepTunnelOpen:options.keep_tunnel_open:b maxRetriesAnHour:options.max_retries_an_hour:i minRetryInterval:options.min_retry_interval:i")
			c.transport(src, "useEncryption:options.use_encryption:b useCompression:options.use_compression:b", "")
			c.readSecret(src, "secretKey", "secret_key")
		}
		c.e.TargetName, _ = c.out["server_name"].(string)
		if slices.Contains([]string{"stcp", "sudp", "xtcp"}, t) {
			c.e.TargetType = t
		}
		delete(c.out, "type")
		delete(c.out, "server_name")
		if c.e.TargetName == "" {
			c.invalid("server_name", "必须填写目标隧道名称")
		}
	} else {
		c.out["local_ip"] = "127.0.0.1"
		if c.ini {
			if role, ok := src["role"]; ok && role == "server" {
				delete(src, "role")
			}
			c.copyFields(src, "local_ip:local_ip:s local_port:local_port:i remote_port:remote_port:i custom_domains:custom_domains:l subdomain:subdomain:s group:lb_group:s http_user:options.http_user:s route_by_http_user:options.route_by_http_user:s host_header_rewrite:options.host_header_rewrite:s locations:options.locations:l use_encryption:options.use_encryption:b use_compression:options.use_compression:b bandwidth_limit:options.bandwidth_limit:s bandwidth_limit_mode:options.bandwidth_limit_mode:s proxy_protocol_version:options.proxy_protocol_version:s health_check_type:options.health_check.type:s health_check_url:options.health_check.path:s health_check_timeout_s:options.health_check.timeout_seconds:i health_check_max_failed:options.health_check.max_failed:i health_check_interval_s:options.health_check.interval_seconds:i")
			c.readSecret(src, "sk", "secret_key")
			c.readSecret(src, "http_pwd", "http_password")
			c.readSecret(src, "group_key", "lb_group_key")
			legacyHeaders := object{}
			for k, v := range src {
				if name, ok := strings.CutPrefix(k, "header_"); ok {
					legacyHeaders[name] = v
					delete(src, k)
				}
			}
			c.headerValues(legacyHeaders, "header_*", "request_headers")
		} else {
			c.copyFields(src, "localIP:local_ip:s localPort:local_port:i remotePort:remote_port:i customDomains:custom_domains:l subdomain:subdomain:s httpUser:options.http_user:s routeByHTTPUser:options.route_by_http_user:s hostHeaderRewrite:options.host_header_rewrite:s locations:options.locations:l")
			c.transport(src, "useEncryption:options.use_encryption:b useCompression:options.use_compression:b bandwidthLimit:options.bandwidth_limit:s bandwidthLimitMode:options.bandwidth_limit_mode:s proxyProtocolVersion:options.proxy_protocol_version:s", "")
			c.inside(src, "healthCheck", "type:options.health_check.type:s path:options.health_check.path:s timeoutSeconds:options.health_check.timeout_seconds:i intervalSeconds:options.health_check.interval_seconds:i maxFailed:options.health_check.max_failed:i")
			if v, ok := src["loadBalancer"]; ok {
				delete(src, "loadBalancer")
				sub := c
				sub.path = joinPath(c.path, "loadBalancer")
				if m, ok := v.(object); ok {
					sub.copyFields(m, "group:lb_group:s")
					sub.readSecret(m, "groupKey", "lb_group_key")
					sub.unsupported(m)
				} else {
					c.invalid("loadBalancer", "需要键值对象")
				}
			}
			c.readSecret(src, "secretKey", "secret_key")
			c.readSecret(src, "httpPassword", "http_password")
			c.headers(src, "requestHeaders", "request_headers")
			c.headers(src, "responseHeaders", "response_headers")
		}
		if v, ok := src["multiplexer"]; ok && v == "httpconnect" && t == "tcpmux" {
			delete(src, "multiplexer")
		}
		for _, key := range []string{"allowUsers", "allow_users"} {
			if _, ok := src[key]; ok {
				c.e.Importable = false
				c.p.add("unsupported", "allow_users_unsupported", joinPath(c.path, key), "不忽略现有的允许用户限制，请手动处理该代理", c.e)
				delete(src, key)
			}
		}

		if c.e.Importable && slices.Contains([]string{"stcp", "sudp", "xtcp"}, t) && c.e.credentials["secret_key"] == nil {
			c.warn("private_key_generated", "secret_key", "未填写私有隧道密钥；面板将生成新密钥，原访问端需要更新")
		}
		if c.out["remote_port"] == 0 {
			c.out["remote_port"] = nil
			c.warn("allocate_remote_port", "remote_port", "面板将为此代理分配远程端口")
		}
	}
	c.unsupported(src)
}
func (c cursor) headers(src object, key, to string) {
	raw, ok := src[key]
	if !ok {
		return
	}
	delete(src, key)
	cfg, ok := raw.(object)
	if !ok {
		c.invalid(key, "需要键值对象")
		return
	}
	if values, ok := cfg["set"]; ok {
		delete(cfg, "set")
		if values, ok := values.(object); ok {
			c.headerValues(values, key, to)
		} else {
			c.invalid(key, "头字段需要键值对象")
		}
	}
	sub := c
	sub.path = joinPath(c.path, key)
	sub.unsupported(cfg)
}

// Header values can carry credentials, so map through the same private
// storage as passwords and never attach the map to a preview or audit entry.
func (c cursor) headerValues(headers object, key, to string) {
	if len(headers) == 0 {
		return
	}
	if len(headers) > 64 {
		c.invalid(key, "头字段过多")
		return
	}
	values := map[string]string{}
	for name, raw := range headers {
		v, ok := convert(raw, "s", c.ini)
		if !ok {
			c.invalid(key, "头字段值必须为字符串")
			return
		}
		values[name] = v.(string)
	}
	c.e.credentials[to] = values
	c.e.SecretsSet = append(c.e.SecretsSet, to)
}

func (c cursor) readSecret(src object, key, to string) {
	raw, ok := src[key]
	if !ok {
		return
	}
	delete(src, key)
	v, ok := convert(raw, "s", c.ini)
	if !ok {
		c.invalid(key, "需要字符串")
		return
	}
	if v != "" {
		c.e.credentials[to] = v
		c.e.SecretsSet = append(c.e.SecretsSet, to)
	}
}

func encodeInput[T any](o object) (T, error) {
	var v T
	raw, err := json.Marshal(o)
	if err == nil {
		err = json.Unmarshal(raw, &v)
	}
	if err != nil {
		return v, fmt.Errorf("无法转换白名单配置")
	}
	return v, nil
}
