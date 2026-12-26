package configimport

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"strings"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/frpc"
	"github.com/dingding229/ZFrp/backend/internal/frps"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/store"
	"github.com/dingding229/ZFrp/backend/internal/tunnel"
)

type servers interface {
	ImportCandidates(context.Context, store.Querier) ([]frps.Server, error)
	AuthToken(context.Context, store.Querier, string) (string, error)
	CreateInTx(context.Context, store.Querier, frps.CreateInput, protocol.DesiredState) (string, error)
}
type clients interface {
	CreateInTx(context.Context, store.Querier, frpc.CreateInput, protocol.DesiredState) (string, error)
}
type tunnels interface {
	CreateTunnelInTx(context.Context, store.Querier, tunnel.TunnelCreateInput) (string, error)
	CreateVisitorInTx(context.Context, store.Querier, tunnel.VisitorCreateInput) (string, error)
	ImportTarget(context.Context, store.Querier, string, string, string) (string, string, error)
}
type Module struct {
	db         *store.DB
	servers    servers
	clients    clients
	tunnels    tunnels
	audit      auth.Auditor
	parseSlots chan struct{}
}

func New(db *store.DB, s servers, c clients, t tunnels, a auth.Auditor) *Module {
	return &Module{db: db, servers: s, clients: c, tunnels: t, audit: a, parseSlots: make(chan struct{}, 2)}
}

func (m *Module) Routes(r httpapi.Router) {
	// A decoded byte can occupy six bytes in escaped JSON. Limit the envelope too.
	r.Handle("POST /config-import/preview", httpapi.Admin, m.handle(false), httpapi.WithMaxBody(6*maxContent+65536))
	r.Handle("POST /config-import/confirm", httpapi.Admin, m.handle(true), httpapi.WithMaxBody(6*maxContent+65536))
}

type result struct {
	InstanceID   string                `json:"instance_id"`
	TunnelIDs    []string              `json:"tunnel_ids"`
	VisitorIDs   []string              `json:"visitor_ids"`
	DesiredState protocol.DesiredState `json:"desired_state"`
}

func (m *Module) handle(confirm bool) httpapi.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		w.Header().Set("Cache-Control", "no-store")
		var in request
		if err := httpapi.ReadJSON(r, &in); err != nil {
			return err
		}
		if len(in.Content) > maxContent {
			return apierr.New(http.StatusRequestEntityTooLarge, "payload_too_large", "配置不能超过 1 MiB")
		}
		p, out, err := m.run(r.Context(), in, confirm)
		if err != nil {
			return apierr.New(500, "internal_error", "无法检查或保存导入配置").WithCause(fmt.Errorf("error_type=%T", firstCause(err)))
		}
		if !confirm && !p.tomlTooComplex() {
			return httpapi.WriteJSON(w, http.StatusOK, p)
		}
		if p.CanConfirm {
			return httpapi.WriteJSON(w, http.StatusCreated, out)
		}
		status, code := http.StatusUnprocessableEntity, "validation_failed"
		for _, i := range p.Issues {
			if i.Severity == "conflict" {
				status, code = http.StatusConflict, i.Code
				break
			}
		}
		return httpapi.WriteJSON(w, status, object{"error": object{"code": code, "message": "导入未保存", "request_id": httpapi.RequestID(r.Context()), "issues": p.Issues}})
	}
}

var discard = errors.New("discard config import transaction")

func (m *Module) run(ctx context.Context, in request, confirm bool) (*preview, result, error) {
	p, parseErr := m.parseRequest(ctx, in)
	out := result{TunnelIDs: []string{}, VisitorIDs: []string{}, DesiredState: protocol.DesiredStopped}
	if parseErr != nil {
		return nil, out, parseErr
	}
	if p.Kind == "" || p.unsafe {
		return p, out, nil
	}
	picks := p.pick(in, confirm)
	if in.NodeID == "" {
		p.add("error", "node_required", "node_id", "请选择设备", nil)
	}
	if p.Kind == "frps" && in.PublicHost == "" {
		p.add("error", "public_host_required", "public_host", "请输入供 frpc 使用的公网域名或 IP", nil)
	}
	ctx, committed := instance.WithTransactionEffects(ctx, !confirm)
	err := m.db.Tx(ctx, func(tx *sql.Tx) error {
		var target string
		var err error
		if p.Kind == "frpc" {
			target, err = m.chooseServer(ctx, tx, in, p)
			if err != nil {
				return err
			}
		}
		if p.blocked() {
			return discard
		}
		params := maps.Clone(p.Instance.Fields)
		params["node_id"] = in.NodeID
		if p.Kind == "frps" {
			if p.token != "" {
				params["auth_token"] = p.token
			}
			f, e := encodeInput[frps.CreateInput](params)
			if e != nil {
				return e
			}
			out.InstanceID, err = m.servers.CreateInTx(ctx, tx, f, protocol.DesiredStopped)
		} else {
			params["frps_id"] = target
			f, e := encodeInput[frpc.CreateInput](params)
			if e != nil {
				return e
			}
			out.InstanceID, err = m.clients.CreateInTx(ctx, tx, f, protocol.DesiredStopped)
		}
		if err != nil {
			if p.business(err, nil) {
				return discard
			}
			return err
		}
		if p.Kind == "frpc" {
			if err := m.stageEntries(ctx, tx, p, picks, target, &out); err != nil {
				return err
			}
		}
		p.CanConfirm = !p.blocked() && in.NodeID != ""
		if !confirm || !p.CanConfirm {
			return discard
		}
		return m.audit.Record(ctx, tx, auth.AuditEntry{Actor: "admin", Action: "config_import.confirm", TargetType: p.Kind, TargetID: out.InstanceID, Detail: map[string]any{"tunnel_count": len(out.TunnelIDs), "visitor_count": len(out.VisitorIDs)}})
	})
	if err == nil {
		committed()
	} else if errors.Is(err, discard) {
		err = nil
	}
	if p.truncated {
		p.Issues = append(p.Issues, issue{Severity: "error", Code: "issue_limit", Message: "诊断条目过多，请拆分并简化配置"})
	}
	return p, out, err
}

func (p *preview) pick(in request, confirm bool) map[int]bool {
	selected := map[int]bool{}
	if p.Kind == "frps" {
		if in.FrpsID != "" || in.Tunnels != nil {
			p.add("error", "invalid_selection", "tunnels", "frps 导入不选择上游或代理", nil)
		}
		return selected
	}
	if in.Tunnels == nil {
		if confirm {
			p.add("error", "selection_required", "tunnels", "请显式选择要导入的条目，可为空", nil)
		}
		for _, e := range p.Tunnels {
			if e.Importable {
				selected[e.Index] = true
			}
		}
		return selected
	}
	if len(*in.Tunnels) > maxEntries {
		p.add("error", "entry_limit", "tunnels", "选择条目过多", nil)
		return selected
	}
	for _, s := range *in.Tunnels {
		if s.Index == nil || *s.Index < 0 || *s.Index >= len(p.Tunnels) || selected[*s.Index] {
			p.add("error", "invalid_selection", "tunnels", "无效或重复的导入条目索引", nil)
			continue
		}
		e := p.Tunnels[*s.Index]
		selected[e.Index] = true
		if !e.Importable {
			p.add("error", "entry_not_importable", e.path, "此条目不能导入，需手动处理或取消选择", e)
			continue
		}
		if s.Name != nil {
			e.Fields["name"] = *s.Name
		}
		if s.RemotePort != nil {
			if t := e.Fields["type"]; t != "tcp" && t != "udp" {
				p.add("error", "invalid_selection", "remote_port", "仅 TCP 或 UDP 代理可改远程端口", e)
			} else if *s.RemotePort == 0 {
				e.Fields["remote_port"] = nil
			} else {
				e.Fields["remote_port"] = *s.RemotePort
			}
		}
		if s.BindPort != nil {
			if e.Kind != "visitor" {
				p.add("error", "invalid_selection", "bind_port", "仅访问端可改监听端口", e)
			} else {
				e.Fields["bind_port"] = *s.BindPort
			}
		}
	}
	return selected
}

func (m *Module) chooseServer(ctx context.Context, q store.Querier, in request, p *preview) (string, error) {
	all, err := m.servers.ImportCandidates(ctx, q)
	if err != nil {
		return "", err
	}
	proto, _ := p.Instance.Fields["transport_protocol"].(string)
	var selected *candidate
	n := 0
	for _, s := range all {
		port := s.BindPort
		if proto == "kcp" {
			port = s.KCPBindPort
		}
		if proto == "quic" {
			port = s.QUICBindPort
		}
		c := candidate{s.ID, s.Name, s.PublicHost, port}
		if port == p.port && sameHost(s.PublicHost, p.host) {
			if n < maxEntries {
				p.FrpsCandidates = append(p.FrpsCandidates, c)
			}
			n++
		}
		if in.FrpsID == s.ID {
			selected = &c
		}
	}
	if n == 1 {
		p.SuggestedFrpsID = p.FrpsCandidates[0].ID
	}
	target := in.FrpsID
	if target == "" {
		target = p.SuggestedFrpsID
	}
	switch {
	case target == "":
		if n > 1 {
			p.add("error", "ambiguous_frps", "frps_id", "有多台匹配的 frps，请选择对应实例", nil)
		} else {
			p.add("error", "frps_required", "frps_id", "没有匹配的面板 frps；请先接管原 frps，再选对应实例", nil)
		}
		return "", nil
	case in.FrpsID != "" && selected == nil:
		p.add("error", "frps_required", "frps_id", "请选择面板内的 frps；不支持连接面板外的 frps", nil)
		return "", nil
	case selected != nil && (selected.Port != p.port || !sameHost(selected.PublicHost, p.host)):
		p.add("warning", "server_changed", "frps_id", "所选 frps 的地址或端口与配置不同；使用所选 frps 的连接设置", nil)
	}
	if p.token != "" {
		token, err := m.servers.AuthToken(ctx, q, target)
		if err != nil {
			return "", err
		}
		if token != p.token {
			p.add("warning", "token_changed", "auth.token", "配置的 token 与所选 frps 不同；使用面板保存的 token", nil)
		}
	}
	return target, nil
}
func sameHost(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	x, e := netip.ParseAddr(a)
	y, f := netip.ParseAddr(b)
	if e == nil && f == nil {
		return x.Unmap() == y.Unmap()
	}
	return strings.EqualFold(strings.TrimSuffix(a, "."), strings.TrimSuffix(b, "."))
}

func (m *Module) stageEntries(ctx context.Context, q store.Querier, p *preview, picks map[int]bool, frpsID string, out *result) error {
	renames := map[string][]string{}
	for _, e := range p.Tunnels {
		if !picks[e.Index] || e.Kind != "proxy" {
			continue
		}
		params := maps.Clone(e.Fields)
		params["frpc_id"] = out.InstanceID
		if len(e.credentials) > 0 {
			params["secrets"] = e.credentials
		}
		in, err := encodeInput[tunnel.TunnelCreateInput](params)
		if err != nil {
			return err
		}
		id, err := m.tunnels.CreateTunnelInTx(ctx, q, in)
		if err != nil {
			if p.business(err, e) {
				continue
			}
			return err
		}
		out.TunnelIDs = append(out.TunnelIDs, id)
		name, _ := e.Fields["name"].(string)
		if name != e.sourceName {
			renames[e.sourceName] = append(renames[e.sourceName], name)
		}
	}
	for _, e := range p.Tunnels {
		if !picks[e.Index] || e.Kind != "visitor" {
			continue
		}
		// The target lookup sees both existing private tunnels and earlier selected proxies.
		target := e.TargetName
		if names := renames[target]; len(names) == 1 {
			target = names[0]
		} else if len(names) > 1 {
			p.add("error", "target_unavailable", "server_name", "改名后的目标隧道不唯一", e)
			e.Importable = false
			continue
		}
		id, key, err := m.tunnels.ImportTarget(ctx, q, frpsID, target, e.TargetType)
		if err != nil {
			if apierr.From(err).Status >= 500 {
				return err
			}
			p.add("error", "target_unavailable", "server_name", "所选 frps 上没有唯一且类型一致的目标隧道", e)
			e.Importable = false
			continue
		}
		if old, ok := e.credentials["secret_key"].(string); ok && old != key {
			p.add("warning", "visitor_key_changed", "secret_key", "访问端将使用目标隧道的密钥", e)
		}
		params := maps.Clone(e.Fields)
		params["frpc_id"] = out.InstanceID
		params["tunnel_id"] = id
		in, err := encodeInput[tunnel.VisitorCreateInput](params)
		if err != nil {
			return err
		}
		id, err = m.tunnels.CreateVisitorInTx(ctx, q, in)
		if err != nil {
			if p.business(err, e) {
				continue
			}
			return err
		}
		out.VisitorIDs = append(out.VisitorIDs, id)
	}
	return nil
}

// Business errors are projected, never rendered: even a lower-level error whose
// message contains a raw field value cannot echo that value or reach logs here.
func (p *preview) business(err error, e *entry) bool {
	api := apierr.From(err)
	severity := "error"
	switch api.Status {
	case 400, 404, 422:
	case 409:
		severity = "conflict"
	default:
		return false
	}
	msg := "配置与面板要求不符，请检查对应字段"
	if severity == "conflict" {
		msg = "与面板现有配置或本次选择冲突，请调整对应字段"
	}
	if len(api.Fields) == 0 {
		p.add(severity, api.Code, "", msg, e)
	}
	for _, f := range api.Fields {
		field := f.Field
		// Fields can contain internal related object IDs, never raw error messages.
		if len(field) > 100 {
			field = ""
		}
		code := f.Code
		if severity == "conflict" {
			code = api.Code
		}
		p.add(severity, code, field, msg, e)
	}
	return true
}

// Limit concurrent decoding without holding a slot while waiting for SQLite.
func (m *Module) parseRequest(ctx context.Context, in request) (*preview, error) {
	select {
	case m.parseSlots <- struct{}{}:
		defer func() { <-m.parseSlots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p := interpret(in)
	return p, ctx.Err()
}

func (p *preview) tomlTooComplex() bool {
	return p.Format == "toml" && len(p.Issues) > 0 && p.Issues[0].Code == "toml_structure_limit"
}

// Never include the error message in logs: it can contain SQL values or input.
func firstCause(err error) error {
	for {
		switch e := err.(type) {
		case interface{ Unwrap() []error }:
			if children := e.Unwrap(); len(children) > 0 {
				err = children[0]
				continue
			}
		case interface{ Unwrap() error }:
			if child := e.Unwrap(); child != nil {
				err = child
				continue
			}
		}
		return err
	}
}
