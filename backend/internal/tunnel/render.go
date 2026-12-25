package tunnel

import (
	"context"
	"encoding/json"

	"github.com/dingding229/ZFrp/backend/internal/frpc"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

type object map[string]any

func (m object) str(k, v string) {
	if v != "" {
		m[k] = v
	}
}
func (m object) integer(k string, v *int) {
	if v != nil {
		m[k] = *v
	}
}
func (m object) flag(k string, v *bool) {
	if v != nil {
		m[k] = *v
	}
}
func (m object) headers(k string, v map[string]string) {
	if len(v) > 0 {
		m[k] = object{"set": v}
	}
}

func proxyObject(t tunnelRow) object {
	p := object{"name": t.ID, "type": t.Type}
	o, s := t.Options, t.Secrets
	if o.Plugin != nil {
		p["plugin"] = pluginObject(*o.Plugin, s.PluginPassword, s.PluginRequestHeaders)
	} else {
		p.str("localIP", t.LocalIP)
		p.integer("localPort", t.LocalPort)
	}
	tr := object{}
	if o.UseEncryption {
		tr["useEncryption"] = true
	}
	if o.UseCompression {
		tr["useCompression"] = true
	}
	tr.str("bandwidthLimit", o.BandwidthLimit)
	tr.str("bandwidthLimitMode", o.BandwidthLimitMode)
	tr.str("proxyProtocolVersion", o.ProxyProtocolVersion)
	if len(tr) > 0 {
		p["transport"] = tr
	}
	if t.LBGroup != "" {
		lb := object{"group": t.LBGroup}
		lb.str("groupKey", s.LBGroupKey)
		p["loadBalancer"] = lb
	}
	if h := o.HealthCheck; h != nil {
		hc := object{"type": h.Type}
		hc.integer("timeoutSeconds", h.TimeoutSeconds)
		hc.integer("maxFailed", h.MaxFailed)
		hc.integer("intervalSeconds", h.IntervalSeconds)
		hc.str("path", h.Path)
		p["healthCheck"] = hc
	}
	if isPort(t.Type) {
		p.integer("remotePort", t.RemotePort)
	}
	if isDomain(t.Type) {
		if len(t.CustomDomains) > 0 {
			p["customDomains"] = t.CustomDomains
		}
		if t.Subdomain != nil {
			p.str("subdomain", *t.Subdomain)
		}
	}
	if t.Type == "http" || t.Type == "tcpmux" {
		p.str("httpUser", o.HTTPUser)
		p.str("httpPassword", s.HTTPPassword)
		p.str("routeByHTTPUser", o.RouteByHTTPUser)
	}
	if t.Type == "http" {
		if len(o.Locations) > 0 {
			p["locations"] = o.Locations
		}
		p.str("hostHeaderRewrite", o.HostHeaderRewrite)
		p.headers("requestHeaders", s.RequestHeaders)
		p.headers("responseHeaders", s.ResponseHeaders)
	}
	if t.Type == "tcpmux" {
		p["multiplexer"] = "httpconnect"
	}
	if isPrivate(t.Type) {
		p.str("secretKey", s.SecretKey)
	}
	return p
}
func pluginObject(o pluginOptions, password string, headers map[string]string) object {
	p := object{"type": o.Type}
	switch o.Type {
	case "http_proxy", "static_file":
		p.str("httpUser", o.Username)
		p.str("httpPassword", password)
	case "socks5":
		p.str("username", o.Username)
		p.str("password", password)
	}
	p.str("localAddr", o.LocalAddr)
	p.str("localPath", o.LocalPath)
	p.str("stripPrefix", o.StripPrefix)
	p.str("unixPath", o.UnixPath)
	p.str("hostHeaderRewrite", o.HostHeaderRewrite)
	p.headers("requestHeaders", headers)
	p.flag("enableHTTP2", o.EnableHTTP2)
	p.str("crtPath", o.CRTPath)
	p.str("keyPath", o.KeyPath)
	return p
}
func visitorObject(v visitorRow, s secrets) object {
	p := object{"name": v.ID, "type": v.Type, "serverName": v.TunnelID, "secretKey": s.SecretKey, "bindAddr": v.BindAddr, "bindPort": v.BindPort}
	tr := object{}
	if v.Options.UseEncryption {
		tr["useEncryption"] = true
	}
	if v.Options.UseCompression {
		tr["useCompression"] = true
	}
	if len(tr) > 0 {
		p["transport"] = tr
	}
	if v.Type == "xtcp" {
		o := v.Options
		p.str("protocol", o.Protocol)
		p.flag("keepTunnelOpen", o.KeepTunnelOpen)
		p.integer("maxRetriesAnHour", o.MaxRetriesAnHour)
		p.integer("minRetryInterval", o.MinRetryInterval)
	}
	return p
}

// ProxiesFor joins the caller's configuration snapshot and never opens a second connection.
func (m *Module) ProxiesFor(ctx context.Context, q store.Querier, frpcID string) (frpc.Proxies, error) {
	out := frpc.Proxies{Proxies: []json.RawMessage{}, Visitors: []json.RawMessage{}}
	ts, err := readRows(ctx, q, scanTunnel, tunnelSelect+` WHERE frpc_id=? AND enabled=1 ORDER BY id`, frpcID)
	if err != nil {
		return out, err
	}
	for _, t := range ts {
		if err := m.open(&t); err != nil {
			return out, err
		}
		b, err := json.Marshal(proxyObject(t))
		if err != nil {
			return out, err
		}
		out.Proxies = append(out.Proxies, b)
	}
	vs, err := readRows(ctx, q, scanVisitor, visitorSelect+` WHERE v.frpc_id=? AND v.enabled=1 AND t.enabled=1 ORDER BY v.id`, frpcID)
	if err != nil {
		return out, err
	}
	for _, v := range vs {
		t, err := getTunnel(ctx, q, v.TunnelID)
		if err != nil {
			return out, err
		}
		if err := m.open(&t); err != nil {
			return out, err
		}
		b, err := json.Marshal(visitorObject(v, t.Secrets))
		if err != nil {
			return out, err
		}
		out.Visitors = append(out.Visitors, b)
	}
	return out, nil
}
