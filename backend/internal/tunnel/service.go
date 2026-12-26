package tunnel

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/frps"
	"github.com/dingding229/ZFrp/backend/internal/id"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

func nowMillis() int64 { return store.Millis(time.Now()) }
func freshKey() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func (m *Module) tunnelMutation(ctx context.Context, action, tunnelID string, in *tunnelInput, p *tunnelPatch) (tunnelRow, error) {
	ctx, committed := instance.WithTransactionEffects(ctx, false)
	var row tunnelRow
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		var err error
		row, err = m.tunnelMutationInTx(ctx, tx, action, tunnelID, in, p)
		return err
	})
	if err == nil {
		committed()
	}
	return row, err
}

// CreateTunnelInTx uses the same creation path as the HTTP endpoint.
func (m *Module) CreateTunnelInTx(ctx context.Context, tx store.Querier, in TunnelCreateInput) (string, error) {
	row, err := m.tunnelMutationInTx(ctx, tx, "tunnel.create", "", &in, nil)
	return row.ID, err
}

func (m *Module) tunnelMutationInTx(ctx context.Context, tx store.Querier, action, tunnelID string, in *tunnelInput, p *tunnelPatch) (tunnelRow, error) {
	var t tunnelRow
	changedIDs := map[string]bool{}
	err := func() error {
		create := in != nil
		var previous tunnelRow
		if create {
			t = tunnelRow{ID: id.New(id.Tunnel), FrpcID: in.FrpcID, Type: in.Type, fields: in.fields, Status: "waiting", CreatedAt: nowMillis()}
			if err := in.Secrets.apply(&t.Secrets); err != nil {
				return err
			}

			if t.FrpcID == "" {
				return invalid("frpc_id", "请选择 frpc")
			}
			if isPrivate(t.Type) && t.Secrets.SecretKey == "" {
				t.Secrets.SecretKey = freshKey()
			}
			if err := m.requireWritableClient(ctx, tx, t.FrpcID); err != nil {
				return err
			}
			c, err := m.Clients.Get(ctx, tx, t.FrpcID)
			if err != nil {
				return err
			}
			t.FrpsID = c.FrpsID
		} else {
			var err error
			previous, err = getTunnel(ctx, tx, tunnelID)
			if err != nil {
				return err
			}
			if err = m.open(&previous); err != nil {
				return err
			}
			t = previous
			if action != "tunnel.delete" {
				if err := m.requireWritableClient(ctx, tx, t.FrpcID); err != nil {
					return err
				}
			}
			if p != nil {
				if p.ExpectedUpdatedAt.set && !store.FromMillis(previous.UpdatedAt).Equal(p.ExpectedUpdatedAt.value) {
					return apierr.Conflict("stale_object", "隧道已被其他请求修改，请重新加载后再提交")
				}
				changed, err := p.apply(&t)
				if err != nil {
					return err
				}
				if !changed {
					return invalid("body", "至少填写一个要修改的字段")
				}
				if !p.disablesOnly() {
					if err := cleanEditedSecrets(previous, &t, *p); err != nil {
						return err
					}
				}
				if p.Options.set && t.Options.Plugin != nil && previous.Options.Plugin == nil && !p.LocalIP.set {
					t.LocalIP = ""
				}
			}

		}
		toDeploy := map[string]bool{}
		if action == "tunnel.delete" {
			toDeploy[t.FrpcID] = true
			if err := m.dependentVisitors(ctx, tx, t.ID, true, toDeploy, changedIDs); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM tunnels WHERE id=?`, t.ID); err != nil {
				return err
			}
		} else if !p.disablesOnly() {
			s, err := m.Servers.Get(ctx, tx, t.FrpsID)
			if err != nil {
				return err
			}
			var original *tunnelRow
			if !create {
				original = &previous
			}
			members, cs, port, err := m.planTunnelChange(ctx, tx, s, &t, original, p != nil && p.ApplyToGroup.value, conflictChecks{keys: true, options: true})
			if err != nil {
				return err
			}
			if len(cs) > 0 {
				return conflictError(cs)
			}
			if isPort(t.Type) && t.RemotePort == nil {
				t.RemotePort = port
			}
			for _, member := range members {
				old, next := member.before, &member.after
				if isPort(t.Type) {
					next.RemotePort = t.RemotePort
				}

				if reflect.DeepEqual(groupFields(old), groupFields(*next)) {
					continue
				}
				if err := m.requireWritableClient(ctx, tx, next.FrpcID); err != nil {
					return err
				}
				if err := m.persistMutation(ctx, tx, old, next, false, toDeploy, changedIDs); err != nil {
					return err
				}
				if err := m.recordMutation(ctx, tx, action, "tunnel", next.ID, next.Name, next.Type, next.FrpcID); err != nil {
					return err
				}
			}
		}
		if action != "tunnel.delete" {
			if err := m.persistMutation(ctx, tx, previous, &t, create, toDeploy, changedIDs); err != nil {
				return err
			}
		}

		changedIDs[t.ID] = true
		return m.commitEffects(ctx, tx, action, "tunnel", t.ID, t.Name, t.Type, t.FrpcID, toDeploy)
	}()
	if err == nil {
		instance.AfterCommit(ctx, func() { m.publish(changedIDs) })
	}
	return t, err
}

func (m *Module) recordMutation(ctx context.Context, q store.Querier, action, target, id, name, typ, frpcID string) error {
	if instance.IsPreview(ctx) {
		return nil
	}
	return m.Audit.Record(ctx, q, auth.AuditEntry{Actor: "admin", Action: action, TargetType: target, TargetID: id, Detail: map[string]any{"name": name, "type": typ, "frpc_id": frpcID}})
}

func pluginType(p *pluginOptions) string {
	if p == nil {
		return ""
	}
	return p.Type
}
func passwordPlugin(typ string) bool {
	return typ == "http_proxy" || typ == "socks5" || typ == "static_file"
}
func headerPlugin(typ string) bool {
	return typ == "http2http" || typ == "http2https" || typ == "https2http" || typ == "https2https"
}
func cleanEditedSecrets(old tunnelRow, t *tunnelRow, p tunnelPatch) error {
	delta := p.Secrets.value
	if t.LBGroup == "" || (old.LBGroup != t.LBGroup && !delta.LBGroupKey.set) {
		t.Secrets.LBGroupKey = ""
	}
	if p.Options.set && old.Options.HTTPUser != "" && t.Options.HTTPUser == "" && !delta.HTTPPassword.set {
		t.Secrets.HTTPPassword = ""
	}
	before, after := pluginType(old.Options.Plugin), pluginType(t.Options.Plugin)
	if before != after {
		if !passwordPlugin(after) || !delta.PluginPassword.set {
			t.Secrets.PluginPassword = ""
		}
		t.Secrets.PluginRequestHeaders = nil
		if headerPlugin(after) {
			// Apply only explicit new values, never carry credentials across plugins.
			change := secretPatch{PluginRequestHeaders: delta.PluginRequestHeaders}
			if err := change.apply(&t.Secrets); err != nil {
				return err
			}
		}
	} else if p.Options.set && old.Options.Plugin != nil && old.Options.Plugin.Username != "" && t.Options.Plugin.Username == "" && !delta.PluginPassword.set {
		t.Secrets.PluginPassword = ""
	}
	return nil
}

type sharedFields struct {
	RemotePort                           *int
	Domains                              []string
	Subdomain                            *string
	Locations                            []string
	RouteUser, User, Password, Host, Key string
	Request, Response                    map[string]string
}

func groupFields(t tunnelRow) sharedFields {
	o, s := t.Options, t.Secrets
	return sharedFields{t.RemotePort, t.CustomDomains, t.Subdomain, o.Locations, o.RouteByHTTPUser, o.HTTPUser, s.HTTPPassword, o.HostHeaderRewrite, s.LBGroupKey, s.RequestHeaders, s.ResponseHeaders}
}
func copySharedFields(dst *tunnelRow, src tunnelRow) {
	f := groupFields(src)
	dst.RemotePort = f.RemotePort
	dst.CustomDomains = slices.Clone(f.Domains)
	dst.Subdomain = f.Subdomain
	dst.Options.Locations = slices.Clone(f.Locations)
	dst.Options.RouteByHTTPUser = f.RouteUser
	dst.Options.HTTPUser = f.User
	dst.Options.HostHeaderRewrite = f.Host
	dst.Secrets.HTTPPassword = f.Password
	dst.Secrets.LBGroupKey = f.Key
	dst.Secrets.RequestHeaders = maps.Clone(f.Request)
	dst.Secrets.ResponseHeaders = maps.Clone(f.Response)
}

// planTunnelChange is shared by advisory checks and transactional saves. With
// group apply, validation sees the projected peers rather than old listeners.
// In particular a null TCP port is allocated once, against group outsiders.
type memberChange struct{ before, after tunnelRow }

func (m *Module) planTunnelChange(ctx context.Context, q store.Querier, s frps.Server, t *tunnelRow, original *tunnelRow, apply bool, checks conflictChecks) ([]memberChange, []conflict, *int, error) {
	originalGroup := ""
	if original != nil && original.ID == t.ID && original.FrpsID == t.FrpsID && original.Type == t.Type && original.LBGroup == t.LBGroup {
		originalGroup = original.LBGroup
	}
	if apply && originalGroup == "" {
		return nil, nil, nil, invalid("apply_to_group", "仅可就地修改已有组的共享字段；不能同时改变组成员资格")
	}
	if original != nil && !validName(t.Name) {
		return nil, nil, nil, invalid("name", "名称须为 1 至 64 字符且不能全为空白")
	}
	if err := checkShape(t, !checks.keys); err != nil {
		return nil, nil, nil, err
	}
	if checks.keys && isPrivate(t.Type) && t.Secrets.SecretKey == "" {
		return nil, nil, nil, invalid("secrets.secret_key", "私有隧道密钥不能为空")
	}
	others, err := readRows(ctx, q, scanTunnel, tunnelSelect+` WHERE frps_id=? AND id<>? ORDER BY id`, t.FrpsID, t.ID)
	if err != nil {
		return nil, nil, nil, err
	}
	var members []memberChange
	if apply {
		for i, old := range others {
			if old.LBGroup != originalGroup || old.Type != t.Type {
				continue
			}
			if checks.keys {
				if err := m.open(&old); err != nil {
					return nil, nil, nil, err
				}
			}
			next := old
			copySharedFields(&next, *t)
			if err := checkShape(&next, !checks.keys); err != nil {
				return nil, nil, nil, err
			}
			others[i] = next
			members = append(members, memberChange{old, next})
		}
	}
	blocked, err := m.blockedProxyPorts(ctx, q, s, t.Type)
	if err != nil {
		return nil, nil, nil, err
	}
	cs, port, err := m.analyze(s, *t, others, blocked, checks, originalGroup)
	return members, cs, port, err
}

func (m *Module) persistMutation(ctx context.Context, q store.Querier, previous tunnelRow, t *tunnelRow, create bool, toDeploy, changedIDs map[string]bool) error {
	renderChanged := proxyChanged(previous, *t)
	if renderChanged {
		if t.Enabled {
			inst, err := m.lookupInstance(ctx, q, t.FrpcID)
			if err != nil {
				return err
			}
			t.RevisionFloor = inst.Sync.LatestRevision
		}
		toDeploy[t.FrpcID] = true
		t.Status = "waiting"
		t.StatusError = ""
	}
	if !t.Enabled {
		t.Status = "unknown"
		t.StatusError = ""
	}
	if !create && (renderChanged || previous.Name != t.Name) {
		if err := m.dependentVisitors(ctx, q, t.ID, renderChanged, toDeploy, changedIDs); err != nil {
			return err
		}
	}
	t.UpdatedAt = max(nowMillis(), previous.UpdatedAt+1)
	changedIDs[t.ID] = true
	return m.writeTunnel(ctx, q, t, create)
}

func proxyChanged(a, b tunnelRow) bool {
	if a.Enabled != b.Enabled {
		return true
	}
	if !b.Enabled {
		return false
	}
	x, _ := json.Marshal(proxyObject(a))
	y, _ := json.Marshal(proxyObject(b))
	return !bytes.Equal(x, y)
}
func (m *Module) dependentVisitors(ctx context.Context, q store.Querier, target string, deploy bool, toDeploy, changed map[string]bool) error {
	vs, err := readRows(ctx, q, scanVisitor, visitorSelect+` WHERE v.target_tunnel_id=?`, target)
	if err != nil {
		return err
	}
	for _, v := range vs {
		changed[v.ID] = true
		if deploy {
			toDeploy[v.FrpcID] = true
		}
	}
	return nil
}

// The instance lookup must share the write transaction with the child mutation,
// so it is serialized with frpc deletion and its check for dependent rows.
func (m *Module) requireWritableClient(ctx context.Context, q store.Querier, id string) error {
	inst, err := m.lookupInstance(ctx, q, id)
	if err != nil {
		return err
	}
	if inst.Deleting {
		return apierr.Conflict("deleting", "frpc 正在删除")
	}
	return nil
}

func (m *Module) commitEffects(ctx context.Context, q store.Querier, action, target, id, name, typ, frpcID string, toDeploy map[string]bool) error {
	for _, c := range slices.Sorted(maps.Keys(toDeploy)) {
		if action == "tunnel.delete" || action == "visitor.delete" {
			inst, err := m.lookupInstance(ctx, q, c)
			if err != nil {
				return err
			}
			if inst.Deleting {
				// Removing stale dependents must not require deploying to an instance being removed.
				continue
			}
		}
		if err := m.Instances.RequestDeploy(ctx, q, c, action); err != nil {
			return err
		}
	}
	return m.recordMutation(ctx, q, action, target, id, name, typ, frpcID)
}
func (m *Module) publish(ids map[string]bool) {
	if m.Bus != nil {
		for _, id := range slices.Sorted(maps.Keys(ids)) {
			m.Bus.Publish(events.TunnelChanged, id, nil)
		}
	}
}

func (m *Module) visitorMutation(ctx context.Context, action, visitorID string, in *visitorInput, p *visitorPatch) (visitorRow, error) {
	ctx, committed := instance.WithTransactionEffects(ctx, false)
	var row visitorRow
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		var err error
		row, err = m.visitorMutationInTx(ctx, tx, action, visitorID, in, p)
		return err
	})
	if err == nil {
		committed()
	}
	return row, err
}

// CreateVisitorInTx uses the same creation path as the HTTP endpoint.
func (m *Module) CreateVisitorInTx(ctx context.Context, tx store.Querier, in VisitorCreateInput) (string, error) {
	row, err := m.visitorMutationInTx(ctx, tx, "visitor.create", "", &in, nil)
	return row.ID, err
}

func (m *Module) visitorMutationInTx(ctx context.Context, tx store.Querier, action, visitorID string, in *visitorInput, p *visitorPatch) (visitorRow, error) {
	var v visitorRow
	err := func() error {
		create := in != nil
		var previous visitorRow
		if create {
			if in.FrpcID == "" || in.TunnelID == "" {
				return invalid("tunnel_id", "请选择 frpc 和目标隧道")
			}
			if err := m.requireWritableClient(ctx, tx, in.FrpcID); err != nil {
				return err
			}
			c, err := m.Clients.Get(ctx, tx, in.FrpcID)
			if err != nil {
				return err
			}
			t, err := getTunnel(ctx, tx, in.TunnelID)
			if err != nil {
				return err
			}
			if c.FrpsID != t.FrpsID || !isPrivate(t.Type) {
				return invalid("tunnel_id", "目标须为同一台 frps 上的 STCP、SUDP 或 XTCP 隧道")
			}
			v = visitorRow{ID: id.New(id.Visitor), FrpcID: c.ID, FrpsID: c.FrpsID, TunnelID: t.ID, Type: t.Type, TunnelName: t.Name, TargetEnabled: t.Enabled, visitorFields: in.visitorFields, CreatedAt: nowMillis()}
		} else {
			var err error
			previous, err = getVisitor(ctx, tx, visitorID)
			if err != nil {
				return err
			}
			v = previous
			if action != "visitor.delete" {
				if err := m.requireWritableClient(ctx, tx, v.FrpcID); err != nil {
					return err
				}
			}
			if p != nil && !p.apply(&v) {
				return invalid("body", "至少填写一个要修改的字段")
			}
		}
		toDeploy := map[string]bool{}
		if action == "visitor.delete" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM visitors WHERE id=?`, v.ID); err != nil {
				return err
			}
			if v.TargetEnabled && v.Enabled {
				toDeploy[v.FrpcID] = true
			}
		} else {
			if err := m.checkVisitor(ctx, tx, &v); err != nil {
				return err
			}
			v.UpdatedAt = nowMillis()
			if err := writeVisitor(ctx, tx, v, create); err != nil {
				return err
			}
			if v.TargetEnabled && (previous.Enabled != v.Enabled || v.Enabled && (previous.BindAddr != v.BindAddr || previous.BindPort != v.BindPort || !equalVisitorOptions(previous.Options, v.Options))) {
				toDeploy[v.FrpcID] = true
			}
		}
		return m.commitEffects(ctx, tx, action, "visitor", v.ID, v.Name, v.Type, v.FrpcID, toDeploy)
	}()
	if err == nil {
		instance.AfterCommit(ctx, func() { m.publish(map[string]bool{v.ID: true, v.TunnelID: true}) })
	}
	return v, err
}
func equalVisitorOptions(a, b visitorOptions) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}
func (m *Module) checkVisitor(ctx context.Context, q store.Querier, v *visitorRow) error {
	if !validName(v.Name) {
		return invalid("name", "名称须为 1 至 64 字符且不能全为空白")
	}
	if !validPort(v.BindPort) {
		return invalid("bind_port", "监听端口须为 1 至 65535")
	}
	ip, err := bindIP(v.BindAddr)
	if err != nil {
		return err
	}
	v.BindAddr = ip.String()
	o := v.Options
	if o.Protocol != "" && o.Protocol != "quic" && o.Protocol != "kcp" {
		return invalid("options.protocol", "须为 quic 或 kcp")
	}
	if v.Type != "xtcp" && (o.Protocol != "" || o.KeepTunnelOpen != nil || o.MaxRetriesAnHour != nil || o.MinRetryInterval != nil) {
		return invalid("options", "这些访问端选项仅适用于 XTCP")
	}
	if !positive(o.MaxRetriesAnHour, o.MinRetryInterval) {
		return invalid("options", "重试间隔和重试次数须为正整数")
	}
	c, err := m.Clients.Get(ctx, q, v.FrpcID)
	if err != nil {
		return err
	}
	if err := m.checkVisitorServerSockets(ctx, q, *v, c.NodeID, ip); err != nil {
		return err
	}
	candidates, err := readRows(ctx, q, scanVisitor, visitorSelect+` WHERE v.id<>? AND ((v.frpc_id=? AND v.name=?) OR v.bind_port=?) ORDER BY v.id`, v.ID, v.FrpcID, v.Name, v.BindPort)
	if err != nil {
		return err
	}
	for _, u := range candidates {
		if u.FrpcID == v.FrpcID && u.Name == v.Name {
			return apierr.Conflict("name_conflict", "此 frpc 已有同名访问端")
		}
		if u.BindPort != v.BindPort || (u.Type == "sudp") != (v.Type == "sudp") {
			continue
		}
		other, err := m.Clients.Get(ctx, q, u.FrpcID)
		if err != nil {
			return err
		}
		if c.NodeID != other.NodeID {
			continue
		}
		otherIP, err := bindIP(u.BindAddr)
		if err != nil {
			return err
		}
		if bindOverlap(ip, otherIP) {
			return apierr.Conflict("port_conflict", "该节点的监听端口已被其他访问端使用")
		}
	}
	return nil
}
