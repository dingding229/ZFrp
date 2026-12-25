package tunnel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/frpc"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const tunnelSelect = `SELECT id,frpc_id,frps_id,type,name,enabled,local_ip,local_port,remote_port,subdomain,lb_group,
 options,remark,runtime_status,runtime_error,created_at,updated_at,secrets_enc,
 (SELECT json_group_array(domain ORDER BY domain) FROM tunnel_domains WHERE tunnel_id=tunnels.id)
 FROM tunnels`

const visitorSelect = `SELECT v.id,v.frpc_id,v.frps_id,v.target_tunnel_id,t.type,t.name,t.enabled,
 v.name,v.enabled,v.bind_addr,v.bind_port,v.options,v.created_at,v.updated_at
 FROM visitors v JOIN tunnels t ON t.id=v.target_tunnel_id`

type scanner interface{ Scan(...any) error }

func scanTunnel(s scanner) (t tunnelRow, err error) {
	var opt, domains []byte
	err = s.Scan(&t.ID, &t.FrpcID, &t.FrpsID, &t.Type, &t.Name, &t.Enabled, &t.LocalIP, &t.LocalPort, &t.RemotePort, &t.Subdomain, &t.LBGroup, &opt, &t.Remark, &t.Status, &t.StatusError, &t.CreatedAt, &t.UpdatedAt, &t.sealed, &domains)
	if err != nil {
		return t, err
	}
	if err = json.Unmarshal(opt, &t.Options); err != nil {
		return t, err
	}
	err = json.Unmarshal(domains, &t.CustomDomains)
	return t, err
}
func scanVisitor(s scanner) (v visitorRow, err error) {
	var opt []byte
	err = s.Scan(&v.ID, &v.FrpcID, &v.FrpsID, &v.TunnelID, &v.Type, &v.TunnelName, &v.TargetEnabled, &v.Name, &v.Enabled, &v.BindAddr, &v.BindPort, &opt, &v.CreatedAt, &v.UpdatedAt)
	if err == nil {
		err = json.Unmarshal(opt, &v.Options)
	}
	return v, err
}
func readRows[T any](ctx context.Context, q store.Querier, scan func(scanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func getTunnel(ctx context.Context, q store.Querier, id string) (tunnelRow, error) {
	t, err := scanTunnel(q.QueryRowContext(ctx, tunnelSelect+` WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		err = apierr.NotFound("隧道")
	}
	return t, err
}
func getVisitor(ctx context.Context, q store.Querier, id string) (visitorRow, error) {
	v, err := scanVisitor(q.QueryRowContext(ctx, visitorSelect+` WHERE v.id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		err = apierr.NotFound("访问端")
	}
	return v, err
}

// protectedFields stores credentials and write-only HTTP header values together.
// The envelope encoding remains compatible with previously stored credentials.
type protectedFields struct {
	secrets
	RequestHeaders       map[string]string `json:"request_headers,omitempty"`
	ResponseHeaders      map[string]string `json:"response_headers,omitempty"`
	PluginRequestHeaders map[string]string `json:"plugin_request_headers,omitempty"`
}

func (m *Module) open(t *tunnelRow) error {
	if len(t.sealed) == 0 {
		return nil
	}
	p, err := m.Secrets.Open("tunnels.secrets:"+t.ID, t.sealed)
	if err != nil {
		return err
	}
	var protected protectedFields
	if err := json.Unmarshal(p, &protected); err != nil {
		return err
	}
	t.Secrets = protected.secrets
	t.Options.RequestHeaders = protected.RequestHeaders
	t.Options.ResponseHeaders = protected.ResponseHeaders
	if t.Options.Plugin != nil {
		t.Options.Plugin.RequestHeaders = protected.PluginRequestHeaders
	}
	return nil
}
func (m *Module) writeTunnel(ctx context.Context, q store.Querier, t tunnelRow, create bool) error {
	public := t.Options
	protected := protectedFields{secrets: t.Secrets, RequestHeaders: public.RequestHeaders, ResponseHeaders: public.ResponseHeaders}
	public.RequestHeaders = nil
	public.ResponseHeaders = nil
	if public.Plugin != nil {
		plugin := *public.Plugin
		protected.PluginRequestHeaders = plugin.RequestHeaders
		plugin.RequestHeaders = nil
		public.Plugin = &plugin
	}
	opt, err := json.Marshal(public)
	if err != nil {
		return err
	}
	var sealed []byte
	if t.Secrets != (secrets{}) || len(protected.RequestHeaders)+len(protected.ResponseHeaders)+len(protected.PluginRequestHeaders) > 0 {
		p, err := json.Marshal(protected)
		if err != nil {
			return err
		}
		sealed = m.Secrets.Seal("tunnels.secrets:"+t.ID, p)
	}

	if create {
		_, err = q.ExecContext(ctx, `INSERT INTO tunnels (id,frpc_id,frps_id,type,name,enabled,local_ip,local_port,remote_port,subdomain,lb_group,secrets_enc,options,remark,runtime_status,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, t.ID, t.FrpcID, t.FrpsID, t.Type, t.Name, t.Enabled, t.LocalIP, t.LocalPort, t.RemotePort, t.Subdomain, t.LBGroup, sealed, string(opt), t.Remark, t.Status, t.CreatedAt, t.UpdatedAt)
	} else {
		_, err = q.ExecContext(ctx, `UPDATE tunnels SET name=?,enabled=?,local_ip=?,local_port=?,remote_port=?,subdomain=?,lb_group=?,secrets_enc=?,options=?,remark=?,runtime_status=?,runtime_error=?,updated_at=? WHERE id=?`, t.Name, t.Enabled, t.LocalIP, t.LocalPort, t.RemotePort, t.Subdomain, t.LBGroup, sealed, string(opt), t.Remark, t.Status, t.StatusError, t.UpdatedAt, t.ID)
		if err == nil {
			_, err = q.ExecContext(ctx, `DELETE FROM tunnel_domains WHERE tunnel_id=?`, t.ID)
		}
	}
	if err != nil {
		return err
	}
	for _, d := range t.CustomDomains {
		if _, err = q.ExecContext(ctx, `INSERT INTO tunnel_domains (tunnel_id,domain) VALUES (?,?)`, t.ID, d); err != nil {
			return err
		}
	}
	return nil
}
func writeVisitor(ctx context.Context, q store.Querier, v visitorRow, create bool) error {
	opt, err := json.Marshal(v.Options)
	if err != nil {
		return err
	}
	if create {
		_, err = q.ExecContext(ctx, `INSERT INTO visitors (id,frpc_id,frps_id,target_tunnel_id,name,enabled,bind_addr,bind_port,options,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)`, v.ID, v.FrpcID, v.FrpsID, v.TunnelID, v.Name, v.Enabled, v.BindAddr, v.BindPort, string(opt), v.CreatedAt, v.UpdatedAt)
	} else {
		_, err = q.ExecContext(ctx, `UPDATE visitors SET name=?,enabled=?,bind_addr=?,bind_port=?,options=?,updated_at=? WHERE id=?`, v.Name, v.Enabled, v.BindAddr, v.BindPort, string(opt), v.UpdatedAt, v.ID)
	}
	return err
}

func (m *Module) CountByFrpc(ctx context.Context, q store.Querier) (map[string]frpc.TunnelCount, error) {
	rows, err := q.QueryContext(ctx, `SELECT frpc_id,sum(t),sum(v) FROM (SELECT frpc_id,1 AS t,0 AS v FROM tunnels UNION ALL SELECT frpc_id,0,1 FROM visitors) GROUP BY frpc_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]frpc.TunnelCount{}
	for rows.Next() {
		var id string
		var n frpc.TunnelCount
		if err := rows.Scan(&id, &n.Tunnels, &n.Visitors); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

func (m *Module) refs(ctx context.Context, ts []tunnelRow) ([]Ref, error) {
	out := make([]Ref, 0, len(ts))
	clients := map[string]frpc.Client{}
	for _, t := range ts {
		c, ok := clients[t.FrpcID]
		if !ok {
			var err error
			c, err = m.Clients.Get(ctx, m.DB, t.FrpcID)
			if err != nil {
				return nil, err
			}
			clients[t.FrpcID] = c
		}
		out = append(out, Ref{ID: t.ID, Name: t.Name, Type: t.Type, Enabled: t.Enabled, FrpcID: t.FrpcID, FrpsID: t.FrpsID, NodeID: c.NodeID, RuntimeStatus: m.effectiveStatus(t, c.NodeID)})
	}
	return out, nil
}
func (m *Module) List(ctx context.Context) ([]Ref, error) {
	ts, err := readRows(ctx, m.DB, scanTunnel, tunnelSelect+` ORDER BY id`)
	if err != nil {
		return nil, err
	}
	return m.refs(ctx, ts)
}
func (m *Module) Lookup(ctx context.Context, ids []string) (map[string]Ref, error) {
	out := make(map[string]Ref, len(ids))
	ts := make([]tunnelRow, 0, len(ids))
	for _, id := range ids {
		t, err := getTunnel(ctx, m.DB, id)
		if err != nil {
			if apierr.From(err).Status == 404 {
				continue
			}
			return nil, err
		}
		ts = append(ts, t)
	}
	refs, err := m.refs(ctx, ts)
	if err != nil {
		return nil, err
	}
	for _, v := range refs {
		out[v.ID] = v
	}
	return out, nil
}
