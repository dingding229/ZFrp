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
	"github.com/dingding229/ZFrp/backend/internal/store"
)

func nowMillis() int64 { return store.Millis(time.Now()) }
func freshKey() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func (m *Module) tunnelMutation(ctx context.Context, action, tunnelID string, in *tunnelInput, p *tunnelPatch) (tunnelRow, error) {
	var t tunnelRow
	changedIDs := map[string]bool{}
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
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
				if err := cleanEditedSecrets(previous, &t, *p); err != nil {
					return err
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
		} else {
			if err := checkShape(&t, false); err != nil {
				return err
			}
			if isPrivate(t.Type) && t.Secrets.SecretKey == "" {
				return invalid("secrets.secret_key", "私有隧道密钥不能为空")
			}
			s, err := m.Servers.Get(ctx, tx, t.FrpsID)
			if err != nil {
				return err
			}
			others, err := readRows(ctx, tx, scanTunnel, tunnelSelect+` WHERE frps_id=? AND id<>? ORDER BY id`, t.FrpsID, t.ID)
			if err != nil {
				return err
			}
			var peers map[int]tunnelRow
			if p != nil && p.ApplyToGroup.value {
				if previous.LBGroup == "" || previous.LBGroup != t.LBGroup {
					return invalid("apply_to_group", "仅可就地修改已有组的共享字段；不能同时改变组成员资格")
				}
				peers = map[int]tunnelRow{}
				nongroup := make([]tunnelRow, 0, len(others))
				for i, other := range others {
					if other.LBGroup != t.LBGroup || other.Type != t.Type {
						nongroup = append(nongroup, other)
						continue
					}
					if err := m.open(&other); err != nil {
						return err
					}
					peers[i] = other
				}
				// Preview the complete resulting group, not a sequence of intermediate
				// states. In particular a requested null TCP port allocates once for all.
				if t.Type == "tcp" && t.RemotePort == nil {
					if err := m.assignAndCheck(ctx, tx, s, &t, nongroup, previous.LBGroup); err != nil {
						return err
					}
				}
				for i, member := range peers {
					others[i] = member
					copySharedFields(&others[i], t)
					if err := checkShape(&others[i], false); err != nil {
						return err
					}
				}
			}
			if err := m.assignAndCheck(ctx, tx, s, &t, others, previous.LBGroup); err != nil {
				return err
			}
			for i, old := range peers {
				next := &others[i]
				if reflect.DeepEqual(groupFields(old), groupFields(*next)) {
					continue
				}
				if err := m.persistMutation(ctx, tx, old, next, false, toDeploy, changedIDs); err != nil {
					return err
				}
				if err := m.recordMutation(ctx, tx, action, "tunnel", next.ID, next.Name, next.Type, next.FrpcID); err != nil {
					return err
				}
			}
			if err := m.persistMutation(ctx, tx, previous, &t, create, toDeploy, changedIDs); err != nil {
				return err
			}

		}
		changedIDs[t.ID] = true
		return m.commitEffects(ctx, tx, action, "tunnel", t.ID, t.Name, t.Type, t.FrpcID, toDeploy)
	})
	if err == nil {
		m.publish(changedIDs)
	}
	return t, err
}

func (m *Module) recordMutation(ctx context.Context, q store.Querier, action, target, id, name, typ, frpcID string) error {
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

func (m *Module) assignAndCheck(ctx context.Context, q store.Querier, s frps.Server, t *tunnelRow, others []tunnelRow, originalGroup string) error {
	blocked, err := m.blockedProxyPorts(ctx, q, s, t.Type)
	if err != nil {
		return err
	}
	cs, port, err := m.analyze(s, *t, others, blocked, true, originalGroup)
	if err != nil {
		return err
	}
	if len(cs) > 0 {
		return conflictError(cs)
	}
	if isPort(t.Type) && t.RemotePort == nil {
		t.RemotePort = port
	}
	return nil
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
func (m *Module) commitEffects(ctx context.Context, q store.Querier, action, target, id, name, typ, frpcID string, toDeploy map[string]bool) error {
	for _, c := range slices.Sorted(maps.Keys(toDeploy)) {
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
	var v visitorRow
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		create := in != nil
		var previous visitorRow
		if create {
			if in.FrpcID == "" || in.TunnelID == "" {
				return invalid("tunnel_id", "请选择 frpc 和目标隧道")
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
	})
	if err == nil {
		m.publish(map[string]bool{v.ID: true, v.TunnelID: true})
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
