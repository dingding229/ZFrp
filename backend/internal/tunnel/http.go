package tunnel

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/frps"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /tunnels", httpapi.Admin, m.listTunnels)
	r.Handle("POST /tunnels", httpapi.Admin, m.createTunnel)
	r.Handle("POST /tunnels/check", httpapi.Admin, m.checkTunnel)
	r.Handle("POST /tunnels/batch", httpapi.Admin, m.batchTunnels)
	r.Handle("GET /tunnels/{id}", httpapi.Admin, m.getTunnel)
	r.Handle("PATCH /tunnels/{id}", httpapi.Admin, m.patchTunnel)
	r.Handle("DELETE /tunnels/{id}", httpapi.Admin, m.deleteTunnel)
	r.Handle("GET /visitors", httpapi.Admin, m.listVisitors)
	r.Handle("POST /visitors", httpapi.Admin, m.createVisitor)
	r.Handle("GET /visitors/{id}", httpapi.Admin, m.getVisitor)
	r.Handle("PATCH /visitors/{id}", httpapi.Admin, m.patchVisitor)
	r.Handle("DELETE /visitors/{id}", httpapi.Admin, m.deleteVisitor)
}
func accessAddresses(t tunnelRow, s frps.Server) []string {
	out := []string{}
	if isPort(t.Type) && t.RemotePort != nil {
		return append(out, net.JoinHostPort(s.PublicHost, strconv.Itoa(*t.RemotePort)))
	}
	if !isDomain(t.Type) {
		return out
	}
	hosts := append([]string{}, t.CustomDomains...)
	if t.Subdomain != nil && s.SubdomainHost != "" {
		hosts = append(hosts, *t.Subdomain+"."+domainName(s.SubdomainHost))
	}
	port := configuredDomainPort(s, t.Type)
	if port == 0 {
		return out
	}
	for _, h := range hosts {
		if t.Type == "tcpmux" {
			out = append(out, net.JoinHostPort(h, strconv.Itoa(port)))
			continue
		}
		if !(t.Type == "http" && port == 80 || t.Type == "https" && port == 443) {
			h = net.JoinHostPort(h, strconv.Itoa(port))
		}
		if t.Type == "http" && len(t.Options.Locations) > 0 {
			for _, location := range t.Options.Locations {
				out = append(out, t.Type+"://"+h+(&url.URL{Path: location}).EscapedPath())
			}
		} else {
			out = append(out, t.Type+"://"+h)
		}
	}
	return out
}
func (m *Module) tunnelView(t tunnelRow, c instance.Instance, s frps.Server) (tunnelView, error) {
	if err := m.open(&t); err != nil {
		return tunnelView{}, err
	}
	st := m.effectiveStatus(t, c.NodeID)
	msg := t.StatusError
	if st != "error" {
		msg = ""
	}
	return tunnelView{fields: t.fields, HeaderNames: t.Secrets.headerNames(), ID: t.ID, FrpcID: t.FrpcID, FrpsID: t.FrpsID, NodeID: c.NodeID, FrpcName: c.Name, FrpsName: s.Name, NodeName: c.NodeName, Type: t.Type, SecretsSet: t.Secrets.names(), AccessAddresses: accessAddresses(t, s), Status: st, StatusError: msg, Sync: synchronization(c.Sync), CreatedAt: store.FromMillis(t.CreatedAt), UpdatedAt: store.FromMillis(t.UpdatedAt)}, nil
}
func (m *Module) showTunnel(w http.ResponseWriter, r *http.Request, t tunnelRow, status int) error {
	ctx := r.Context()
	c, err := m.Instances.Get(ctx, t.FrpcID)
	if err != nil {
		return err
	}
	s, err := m.Servers.Get(ctx, m.DB, t.FrpsID)
	if err != nil {
		return err
	}
	v, err := m.tunnelView(t, c, s)
	if err != nil {
		return err
	}
	v.TrafficToday = m.lookupTrafficToday(ctx, []string{v.ID})[v.ID]
	return httpapi.WriteJSON(w, status, v)
}

func (m *Module) lookupTrafficToday(ctx context.Context, ids []string) map[string]*TrafficAmount {
	if m.trafficToday == nil || len(ids) == 0 {
		return nil
	}
	amounts, err := m.trafficToday(ctx, ids)
	if err != nil {
		if m.Log != nil && ctx.Err() == nil {
			m.Log.Warn("读取隧道今日流量失败", "error", err)
		}
		return nil
	}
	return amounts
}
func (m *Module) listTunnels(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	page, err := httpapi.ParsePage(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	var filters []string
	var args []any
	for _, f := range []string{"frps_id", "frpc_id", "type"} {
		if v := q.Get(f); v != "" {
			filters = append(filters, f+"=?")
			args = append(args, v)
		}
	}
	if raw := q.Get("enabled"); raw != "" {
		if raw != "true" && raw != "false" {
			return invalid("enabled", "须为 true 或 false")
		}
		filters = append(filters, "enabled=?")
		args = append(args, raw == "true")
	}
	if search := strings.TrimSpace(q.Get("q")); search != "" {
		filters = append(filters, `(instr(lower(name),lower(?))>0 OR instr(lower(remark),lower(?))>0 OR instr(CAST(remote_port AS TEXT),?)>0 OR instr(CAST(local_port AS TEXT),?)>0 OR instr(subdomain,lower(?))>0 OR EXISTS (SELECT 1 FROM tunnel_domains d WHERE d.tunnel_id=tunnels.id AND instr(d.domain,lower(?))>0))`)
		for range 6 {
			args = append(args, search)
		}
	}
	where := ""
	if len(filters) > 0 {
		where = " WHERE " + strings.Join(filters, " AND ")
	}
	ts, err := readRows(ctx, m.DB, scanTunnel, tunnelSelect+where+` ORDER BY created_at DESC,id DESC`, args...)
	if err != nil {
		return err
	}
	out := httpapi.Page[tunnelView]{Items: []tunnelView{}, Page: page.Page, PageSize: page.Size}
	clients := map[string]instance.Instance{}
	servers := map[string]frps.Server{}
	nodeID, status := q.Get("node_id"), q.Get("status")
	for _, t := range ts {
		c, ok := clients[t.FrpcID]
		if !ok {
			c, err = m.Instances.Get(ctx, t.FrpcID)
			if err != nil {
				return err
			}
			clients[t.FrpcID] = c
		}
		if nodeID != "" && c.NodeID != nodeID || status != "" && m.effectiveStatus(t, c.NodeID) != status {
			continue
		}
		out.Total++
		if out.Total <= page.Offset() || len(out.Items) == page.Size {
			continue
		}
		s, ok := servers[t.FrpsID]
		if !ok {
			s, err = m.Servers.Get(ctx, m.DB, t.FrpsID)
			if err != nil {
				return err
			}
			servers[t.FrpsID] = s
		}
		v, err := m.tunnelView(t, c, s)
		if err != nil {
			return err
		}
		out.Items = append(out.Items, v)
	}
	if m.trafficToday != nil && len(out.Items) != 0 {
		ids := make([]string, len(out.Items))
		for i, item := range out.Items {
			ids[i] = item.ID
		}
		amounts := m.lookupTrafficToday(ctx, ids)
		for i, id := range ids {
			out.Items[i].TrafficToday = amounts[id]
		}
	}
	return httpapi.WriteJSON(w, http.StatusOK, out)
}
func (m *Module) getTunnel(w http.ResponseWriter, r *http.Request) error {
	t, err := getTunnel(r.Context(), m.DB, r.PathValue("id"))
	if err != nil {
		return err
	}
	return m.showTunnel(w, r, t, http.StatusOK)
}
func (m *Module) createTunnel(w http.ResponseWriter, r *http.Request) error {
	in := tunnelInput{fields: fields{Enabled: true}}
	if err := httpapi.ReadJSON(r, &in); err != nil {
		return err
	}
	t, err := m.tunnelMutation(r.Context(), "tunnel.create", "", &in, nil)
	if err != nil {
		return err
	}
	return m.showTunnel(w, r, t, http.StatusCreated)
}
func (m *Module) patchTunnel(w http.ResponseWriter, r *http.Request) error {
	var p tunnelPatch
	if err := httpapi.ReadJSON(r, &p); err != nil {
		return err
	}
	t, err := m.tunnelMutation(r.Context(), "tunnel.update", r.PathValue("id"), nil, &p)
	if err != nil {
		return err
	}
	return m.showTunnel(w, r, t, http.StatusOK)
}
func (m *Module) deleteTunnel(w http.ResponseWriter, r *http.Request) error {
	if _, err := m.tunnelMutation(r.Context(), "tunnel.delete", r.PathValue("id"), nil, nil); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

type checkRequest struct {
	ApplyToGroup    bool                 `json:"apply_to_group"`
	FrpcID          string               `json:"frpc_id"`
	Type            string               `json:"type"`
	Exclude         string               `json:"exclude_tunnel_id"`
	Name            fieldPatch[string]   `json:"name"`
	RemotePort      fieldPatch[*int]     `json:"remote_port"`
	CustomDomains   fieldPatch[[]string] `json:"custom_domains"`
	Subdomain       fieldPatch[*string]  `json:"subdomain"`
	LBGroup         fieldPatch[string]   `json:"lb_group"`
	Options         fieldPatch[options]  `json:"options"`
	Locations       fieldPatch[[]string] `json:"locations"`
	RouteByHTTPUser fieldPatch[string]   `json:"route_by_http_user"`
}

func (m *Module) checkTunnel(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	var in checkRequest
	if err := httpapi.ReadJSON(r, &in); err != nil {
		return err
	}
	if in.FrpcID == "" {
		return invalid("frpc_id", "请选择 frpc")
	}
	if in.ApplyToGroup && in.Exclude == "" {
		return invalid("apply_to_group", "整组检查必须指定正在编辑的隧道")
	}
	if in.Options.set && (in.Locations.set || in.RouteByHTTPUser.set) {
		return invalid("options", "不能同时使用 options 与平铺的路由字段")
	}
	c, err := m.Clients.Get(ctx, m.DB, in.FrpcID)
	if err != nil {
		return err
	}
	s, err := m.Servers.Get(ctx, m.DB, c.FrpsID)
	if err != nil {
		return err
	}
	t := tunnelRow{FrpcID: c.ID, FrpsID: c.FrpsID, Type: in.Type}
	var original *tunnelRow
	if in.Exclude != "" {
		old, err := getTunnel(ctx, m.DB, in.Exclude)
		if err != nil {
			return err
		}
		if old.FrpcID != c.ID || old.FrpsID != c.FrpsID || old.Type != in.Type {
			return invalid("exclude_tunnel_id", "只能排除正在编辑的同类型隧道")
		}
		original = &old
		t = old
	}
	in.Name.apply(&t.Name)
	in.RemotePort.apply(&t.RemotePort)
	in.CustomDomains.apply(&t.CustomDomains)
	in.Subdomain.apply(&t.Subdomain)
	in.LBGroup.apply(&t.LBGroup)
	in.Options.apply(&t.Options)
	in.Locations.apply(&t.Options.Locations)
	in.RouteByHTTPUser.apply(&t.Options.RouteByHTTPUser)
	// The check endpoint does not accept secrets. Save also validates any
	// credentials and header values in the same transaction as the mutation.
	_, cs, p, err := m.planTunnelChange(ctx, m.DB, s, &t, original, in.ApplyToGroup, conflictChecks{options: original != nil || in.Options.set})
	if err != nil {
		return err
	}

	return httpapi.WriteJSON(w, http.StatusOK, struct {
		OK        bool       `json:"ok"`
		Suggested *int       `json:"suggested_port"`
		Conflicts []conflict `json:"conflicts"`
	}{len(cs) == 0, p, cs})
}

type batchRequest struct {
	Action string   `json:"action"`
	IDs    []string `json:"ids"`
}
type batchFailure struct {
	ID      string `json:"id"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (m *Module) batchTunnels(w http.ResponseWriter, r *http.Request) error {
	var in batchRequest
	if err := httpapi.ReadJSON(r, &in); err != nil {
		return err
	}
	if in.Action != "enable" && in.Action != "disable" && in.Action != "delete" {
		return invalid("action", "须为 enable、disable 或 delete")
	}
	if len(in.IDs) < 1 || len(in.IDs) > 100 {
		return invalid("ids", "请选择 1 至 100 条隧道")
	}
	seen := map[string]bool{}
	for _, id := range in.IDs {
		if id == "" || seen[id] {
			return invalid("ids", "隧道 ID 不能为空或重复")
		}
		seen[id] = true
	}
	successes := []string{}
	failures := []batchFailure{}
	for _, id := range in.IDs {
		var p *tunnelPatch
		if in.Action != "delete" {
			p = &tunnelPatch{Enabled: fieldPatch[bool]{set: true, value: in.Action == "enable"}}
		}
		if _, err := m.tunnelMutation(r.Context(), "tunnel."+in.Action, id, nil, p); err != nil {
			e := apierr.From(err)
			failures = append(failures, batchFailure{id, e.Code, e.Message})
		} else {
			successes = append(successes, id)
		}
	}
	return httpapi.WriteJSON(w, http.StatusOK, struct {
		Succeeded []string       `json:"succeeded"`
		Failed    []batchFailure `json:"failed"`
	}{successes, failures})
}
func getVisitorView(v visitorRow, c instance.Instance) visitorView {
	return visitorView{visitorFields: v.visitorFields, ID: v.ID, FrpcID: v.FrpcID, NodeID: c.NodeID, NodeName: c.NodeName, TunnelID: v.TunnelID, TunnelName: v.TunnelName, Type: v.Type, Sync: synchronization(c.Sync), CreatedAt: store.FromMillis(v.CreatedAt), UpdatedAt: store.FromMillis(v.UpdatedAt)}
}
func (m *Module) showVisitor(w http.ResponseWriter, r *http.Request, v visitorRow, status int) error {
	c, err := m.Instances.Get(r.Context(), v.FrpcID)
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, status, getVisitorView(v, c))
}
func (m *Module) listVisitors(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	q := r.URL.Query()
	vs, err := readRows(ctx, m.DB, scanVisitor, visitorSelect+` WHERE (?='' OR v.target_tunnel_id=?) AND (?='' OR v.frpc_id=?) ORDER BY v.created_at DESC,v.id DESC`, q.Get("tunnel_id"), q.Get("tunnel_id"), q.Get("frpc_id"), q.Get("frpc_id"))
	if err != nil {
		return err
	}
	items := make([]visitorView, 0, len(vs))
	clients := map[string]instance.Instance{}
	for _, v := range vs {
		c, ok := clients[v.FrpcID]
		if !ok {
			c, err = m.Instances.Get(ctx, v.FrpcID)
			if err != nil {
				return err
			}
			clients[v.FrpcID] = c
		}
		items = append(items, getVisitorView(v, c))
	}
	return httpapi.WriteJSON(w, http.StatusOK, struct {
		Items []visitorView `json:"items"`
	}{items})
}
func (m *Module) getVisitor(w http.ResponseWriter, r *http.Request) error {
	v, err := getVisitor(r.Context(), m.DB, r.PathValue("id"))
	if err != nil {
		return err
	}
	return m.showVisitor(w, r, v, http.StatusOK)
}
func (m *Module) createVisitor(w http.ResponseWriter, r *http.Request) error {
	in := visitorInput{visitorFields: visitorFields{Enabled: true, BindAddr: "127.0.0.1"}}
	if err := httpapi.ReadJSON(r, &in); err != nil {
		return err
	}
	v, err := m.visitorMutation(r.Context(), "visitor.create", "", &in, nil)
	if err != nil {
		return err
	}
	return m.showVisitor(w, r, v, http.StatusCreated)
}
func (m *Module) patchVisitor(w http.ResponseWriter, r *http.Request) error {
	var p visitorPatch
	if err := httpapi.ReadJSON(r, &p); err != nil {
		return err
	}
	v, err := m.visitorMutation(r.Context(), "visitor.update", r.PathValue("id"), nil, &p)
	if err != nil {
		return err
	}
	return m.showVisitor(w, r, v, http.StatusOK)
}
func (m *Module) deleteVisitor(w http.ResponseWriter, r *http.Request) error {
	if _, err := m.visitorMutation(r.Context(), "visitor.delete", r.PathValue("id"), nil, nil); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
