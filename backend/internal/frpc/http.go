package frpc

import (
	"context"
	"database/sql"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/frps"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

var protocols = []string{"tcp", "kcp", "quic", "websocket", "wss"}

type fields struct {
	Name     instance.Optional[string]  `json:"name"`
	Protocol instance.Optional[string]  `json:"transport_protocol"`
	Options  instance.Optional[Options] `json:"options"`
}

type createRequest struct {
	fields
	NodeID     string `json:"node_id"`
	FrpsID     string `json:"frps_id"`
	FRPVersion string `json:"frp_version"`
}

type view struct {
	ID          string        `json:"id"`
	NodeID      string        `json:"node_id"`
	FrpsID      string        `json:"frps_id"`
	FrpsName    string        `json:"frps_name"`
	Name        string        `json:"name"`
	Protocol    string        `json:"transport_protocol"`
	Options     Options       `json:"options"`
	Instance    instance.View `json:"instance"`
	TunnelCount int           `json:"tunnel_count"`
	CreatedAt   time.Time     `json:"created_at"`
	UpdatedAt   time.Time     `json:"updated_at"`
}

func (m *Module) view(c client, i instance.Instance, frpsName string, n TunnelCount) view {
	return view{ID: c.ID, NodeID: c.NodeID, FrpsID: c.FrpsID, FrpsName: frpsName, Name: c.Name, Protocol: c.Protocol, Options: c.Options,
		Instance: m.Instances.View(i), TunnelCount: n.Tunnels, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt}
}

func (f fields) set(c *client, k *instance.Checker) {
	if f.Name.Set {
		k.Require(!f.Name.Null, "name", "不能为 null")
		c.Name = f.Name.V
	}
	if f.Protocol.Set {
		k.Require(!f.Protocol.Null, "transport_protocol", "不能为 null")
		c.Protocol = f.Protocol.V
	}
	if f.Options.Set {
		k.Require(!f.Options.Null, "options", "不能为 null")
		c.Options = f.Options.V
	}
}

func (c client) validate(k *instance.Checker, s frps.Server) {
	k.Require(instance.ValidName(c.Name), "name", "名称为 1 至 64 个字符，首尾不能有空格")
	if !slices.Contains(protocols, c.Protocol) {
		k.Add("transport_protocol", "invalid", "只能为 "+strings.Join(protocols, "、"))
	} else if serverPort(s, c.Protocol) == 0 {
		k.Add("transport_protocol", "transport_unavailable", unavailable(c.Protocol))
	}
	o := c.Options
	k.Require(o.ServerAddrOverride == nil || *o.ServerAddrOverride == "" || instance.ValidHost(*o.ServerAddrOverride), "options.server_addr_override", "应为域名或 IP，不含协议与端口")
	k.Require(o.DNSServer == nil || *o.DNSServer == "" || validHostPort(*o.DNSServer, true), "options.dns_server", "应为 IP，可带端口")
	k.Require(o.NatHoleSTUNServer == nil || *o.NatHoleSTUNServer == "" || validHostPort(*o.NatHoleSTUNServer, false), "options.nat_hole_stun_server", "应为 主机:端口")
	if t := o.Transport; t != nil {
		k.Range("options.transport.pool_count", t.PoolCount, 0, 10000)
		k.Range("options.transport.dial_server_timeout", t.DialServerTimeout, 1, 3600)
		k.Range("options.transport.heartbeat_interval", t.HeartbeatInterval, -1, 86400)
		k.Range("options.transport.heartbeat_timeout", t.HeartbeatTimeout, -1, 86400)
		if a, b := t.HeartbeatInterval, t.HeartbeatTimeout; a != nil && b != nil && *a > 0 && *b > 0 {
			k.Require(*b >= *a, "options.transport.heartbeat_timeout", "不能小于心跳间隔")
		}
	}
	k.LogOptions(o.LogLevel, o.LogMaxDays)
}

// respond 返回单个 frpc。
func (m *Module) respond(w http.ResponseWriter, r *http.Request, status int, id string) error {
	ctx := r.Context()
	i, err := m.Instances.Get(ctx, id)
	if err != nil {
		return err
	}
	c, _, err := m.load(ctx, m.DB, id)
	if err != nil {
		return err
	}
	s, err := m.Servers.Get(ctx, m.DB, c.FrpsID)
	if err != nil {
		return err
	}
	counts, err := m.counts(ctx, m.DB)
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, status, m.view(c, i, s.Name, counts[id]))
}

func (m *Module) handleList(w http.ResponseWriter, r *http.Request) error {
	ctx, q := r.Context(), r.URL.Query()
	list, instances, err := m.listAll(ctx)
	if err != nil {
		return err
	}
	counts, err := m.counts(ctx, m.DB)
	if err != nil {
		return err
	}
	items := []view{}
	for _, c := range list {
		if (q.Get("node_id") == "" || q.Get("node_id") == c.NodeID) && (q.Get("frps_id") == "" || q.Get("frps_id") == c.FrpsID) {
			// frps 实例与其 ID 相同，名称取自同一份列表。
			items = append(items, m.view(c, instances[c.ID], instances[c.FrpsID].Name, counts[c.ID]))
		}
	}
	return httpapi.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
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
	c := client{Client: Client{NodeID: n.ID, FrpsID: in.FrpsID}, Protocol: "tcp"}
	s, err := m.Servers.Get(ctx, tx, in.FrpsID)
	if err != nil {
		if apierr.From(err).Status == http.StatusNotFound {
			return "", apierr.Validation(apierr.FieldError{Field: "frps_id", Code: "not_found", Message: "frps 不存在"})
		}
		return "", err
	}
	si, err := m.Instances.Lookup(ctx, tx, s.ID)
	if err != nil {
		return "", err
	}
	if si.Deleting {
		return "", apierr.Conflict("deleting", "frps 正在删除")
	}
	c.Name = s.Name
	var k instance.Checker
	in.set(&c, &k)
	c.validate(&k, s)
	if err := k.Err(); err != nil {
		return "", err
	}
	if in.FRPVersion == "" {
		in.FRPVersion = si.DesiredVersion
	}
	// 先于实例的重名检查判断，让提示更准确。
	if existing, err := queryClients(ctx, tx, "WHERE node_id = ? AND frps_id = ?", c.NodeID, c.FrpsID); err != nil {
		return "", err
	} else if len(existing) > 0 {
		return "", apierr.Conflict("already_connected", "该设备已连接这台 frps")
	}
	i, err := m.Instances.Create(ctx, tx, instance.NewInstance{NodeID: n.ID, Kind: kind, Name: c.Name, Version: in.FRPVersion, InitialState: initial})
	if err != nil {
		return "", err
	}
	c.ID = i.ID
	if err := m.insert(ctx, tx, c); err != nil {
		return "", err
	}
	return c.ID, m.changed(ctx, tx, c.ID, "frpc.create")
}

func (m *Module) changed(ctx context.Context, tx store.Querier, id, action string) error {
	if err := m.Instances.RequestDeploy(ctx, tx, id, action); err != nil {
		return err
	}
	return m.audit(ctx, tx, action, id)
}

func (m *Module) audit(ctx context.Context, tx store.Querier, action, id string) error {
	if instance.IsPreview(ctx) {
		return nil
	}
	return m.Audit.Record(ctx, tx, auth.AuditEntry{Actor: "admin", Action: action, TargetType: "frpc", TargetID: id})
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
		old, i, err := m.load(ctx, tx, id)
		if err != nil {
			return err
		}
		if i.Deleting {
			return apierr.Conflict("deleting", "frpc 正在删除")
		}
		s, err := m.Servers.Get(ctx, tx, old.FrpsID)
		if err != nil {
			return err
		}
		next := old
		var k instance.Checker
		in.set(&next, &k)
		next.validate(&k, s)
		if err := k.Err(); err != nil {
			return err
		}
		if next.Name != old.Name {
			if err := m.Instances.Rename(ctx, tx, id, next.Name); err != nil {
				return err
			}
			old.Name = next.Name
		}
		if reflect.DeepEqual(old, next) { // 名称不在 frp 配置中，不需要下发
			return m.audit(ctx, tx, "frpc.update", id)
		}
		if err := m.save(ctx, tx, next); err != nil {
			return err
		}
		return m.changed(ctx, tx, id, "frpc.update")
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
		counts, err := m.counts(ctx, tx)
		if err != nil {
			return err
		}
		if n := counts[id]; n.Tunnels+n.Visitors > 0 {
			return apierr.Conflict("frpc_in_use", "仍有隧道或访问端")
		}
		if err := m.Instances.Delete(ctx, tx, id); err != nil {
			return err
		}
		return m.audit(ctx, tx, "frpc.delete", id)
	})
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusAccepted)
	return nil
}
