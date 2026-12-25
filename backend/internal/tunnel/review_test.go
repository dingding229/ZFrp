package tunnel

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/frpc"
	"github.com/dingding229/ZFrp/backend/internal/frps"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

func set[T any](v T) fieldPatch[T] { return fieldPatch[T]{true, v} }
func decodePatch(t *testing.T, raw string) tunnelPatch {
	t.Helper()
	var p tunnelPatch
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	return p
}
func TestAtomicGroupUpdateAndStaleObject(t *testing.T) {
	f := newFixture(t)
	in := request("a", "http", "站点 A", nil)
	in.LBGroup = "shared"
	in.Options.HTTPUser = "old"
	in.Options.Locations = []string{"/old"}
	in.Secrets.HTTPPassword = set("old-password")
	in.Secrets.LBGroupKey = set("old-group-key")
	a := create(t, f, in)
	in.FrpcID = "b"
	in.Name = "站点 B"
	in.LocalPort = ptr(9011)
	b := create(t, f, in)
	ext := request("a", "http", "无关站点", nil)
	ext.CustomDomains = []string{"occupied.example.test"}
	ext.Options.Locations = []string{"/new"}
	create(t, f, ext)
	_, err := f.tunnelMutation(f.ctx, "tunnel.update", a.ID, nil, ptr(decodePatch(t, `{"secrets":{"request_headers":{"Authorization":"different"}}}`)))
	expectCode(t, err, "lb_group_mismatch")
	if fs := apierr.From(err).Fields; len(fs) != 1 || fs[0].Field != b.ID {
		t.Fatalf("expected peer ID in fields: %+v", fs)
	}
	p := decodePatch(t, `{"apply_to_group":true,"custom_domains":["occupied.example.test"],"options":{"locations":["/new"],"http_user":"new","host_header_rewrite":"upstream.example.test"},"secrets":{"http_password":"new-password","lb_group_key":"new-key","request_headers":{"Authorization":"header-token"},"response_headers":{"X-Route":"blue"}}}`)
	_, err = f.tunnelMutation(f.ctx, "tunnel.update", a.ID, nil, &p)
	expectCode(t, err, "domain_conflict")
	fromDB := func(id string) tunnelRow {
		t.Helper()
		r, err := getTunnel(f.ctx, f.DB, id)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.open(&r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	if got := fromDB(b.ID); got.Secrets.LBGroupKey != "old-group-key" || got.UpdatedAt != b.UpdatedAt {
		t.Fatal("failed edit leaked into peer")
	}
	p.CustomDomains = set([]string{"new.example.test"})
	p.ExpectedUpdatedAt = set(store.FromMillis(a.UpdatedAt))
	if _, err = f.tunnelMutation(f.ctx, "tunnel.update", a.ID, nil, &p); err != nil {
		t.Fatal(err)
	}
	x, y := fromDB(a.ID), fromDB(b.ID)
	if x.FrpcID != "a" || y.FrpcID != "b" || *y.LocalPort != 9011 || y.Name != "站点 B" || x.UpdatedAt <= a.UpdatedAt || y.UpdatedAt <= b.UpdatedAt || !reflect.DeepEqual(groupFields(x), groupFields(y)) || y.Secrets.RequestHeaders["Authorization"] != "header-token" || y.Secrets.HTTPPassword != "new-password" || y.Secrets.LBGroupKey != "new-key" || y.Options.HostHeaderRewrite != "upstream.example.test" {
		t.Fatalf("shared config not updated atomically or non-shared fields changed")
	}
	var n int
	if err := f.DB.QueryRowContext(f.ctx, `SELECT count(DISTINCT instance_id) FROM test_deploys WHERE reason='tunnel.update'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("expected deploy for both group clients: %d %v", n, err)
	}
	_, err = f.tunnelMutation(f.ctx, "tunnel.update", a.ID, nil, &p)
	expectCode(t, err, "stale_object")
}

func TestEditedCredentialsDoNotSurviveScopeChange(t *testing.T) {
	f := newFixture(t)
	modify := func(id, raw string) tunnelRow {
		t.Helper()
		p := decodePatch(t, raw)
		r, err := f.tunnelMutation(f.ctx, "tunnel.update", id, nil, &p)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	for _, explicit := range []bool{false, true} {
		in := request("a", "tcp", "插件隧道", nil)
		if explicit {
			in.Name = "显式清除"
		}
		in.LocalPort = nil
		in.Options.Plugin = &pluginOptions{Type: "socks5", Username: "old"}
		in.LBGroup = in.Name
		in.Secrets.LBGroupKey = set("group-secret")
		in.Secrets.PluginPassword = set("plugin-secret")
		row := create(t, f, in)
		raw := `{"lb_group":"","options":{"plugin":{"type":"http_proxy","username":"new"}}}`
		if explicit {
			raw = `{"lb_group":"","options":{"plugin":{"type":"http_proxy","username":"new"}},"secrets":{"lb_group_key":"","plugin_password":""}}`
		}
		r := modify(row.ID, raw)
		if r.Secrets.LBGroupKey != "" || r.Secrets.PluginPassword != "" {
			t.Fatal("old credentials survived group leave or plugin change")
		}
		modify(row.ID, `{"secrets":{"plugin_password":"new-password"}}`)
		r = modify(row.ID, `{"options":{},"local_port":9010}`)
		if r.Options.Plugin != nil || r.Secrets.PluginPassword != "" {
			t.Fatal("disabling plugin retained its password")
		}
	}
	h := request("a", "http", "认证", nil)
	h.Options.HTTPUser = "name"
	h.Secrets.HTTPPassword = set("previous")
	h.Options.Plugin = &pluginOptions{Type: "http2http", LocalAddr: "127.0.0.1:8081"}
	h.LocalPort = nil
	h.Secrets.PluginRequestHeaders = set(map[string]*string{"Authorization": ptr("old-plugin-header")})
	row := create(t, f, h)
	r := modify(row.ID, `{"options":{"plugin":{"type":"http2https","local_addr":"127.0.0.1:8443"}},"secrets":{"plugin_request_headers":{"X-New":"replacement"}}}`)
	if r.Secrets.HTTPPassword != "" || len(r.Secrets.PluginRequestHeaders) != 1 || r.Secrets.PluginRequestHeaders["X-New"] != "replacement" {
		t.Fatal("old site password or plugin headers survived")
	}
}

func TestRejectedFrpCombinationsAndWildcard(t *testing.T) {
	f := newFixture(t)
	makePlugin := func(typ string) tunnelInput {
		in := request("a", typ, "插件", nil)
		in.LocalPort = nil
		in.Options.Plugin = &pluginOptions{Type: "socks5"}
		return in
	}
	for _, typ := range []string{"udp", "sudp"} {
		p := makePlugin(typ)
		_, err := f.tunnelMutation(f.ctx, "tunnel.create", "", &p, nil)
		expectCode(t, err, "validation_failed")
	}
	p := makePlugin("tcp")
	p.Options.HealthCheck = &healthCheck{Type: "tcp"}
	_, err := f.tunnelMutation(f.ctx, "tunnel.create", "", &p, nil)
	expectCode(t, err, "validation_failed")
	p.Options.HealthCheck = nil
	p.Secrets.PluginPassword = set("opaque")
	_, err = f.tunnelMutation(f.ctx, "tunnel.create", "", &p, nil)
	expectCode(t, err, "validation_failed")
	h := request("a", "http", "空认证", nil)
	h.Secrets.HTTPPassword = set("opaque")
	_, err = f.tunnelMutation(f.ctx, "tunnel.create", "", &h, nil)
	expectCode(t, err, "validation_failed")
	h.Secrets = secretPatch{}
	h.CustomDomains = []string{"*"}
	create(t, f, h)
	h.Name = "具体域名"
	h.CustomDomains = []string{"site.example.test"}
	create(t, f, h)
	p = makePlugin("tcp")
	p.Options.Plugin = &pluginOptions{Type: "https2https", LocalAddr: "127.0.0.1:8443", CRTPath: "/test/cert.pem"}
	_, err = f.tunnelMutation(f.ctx, "tunnel.create", "", &p, nil)
	expectCode(t, err, "validation_failed")
}

type sqlServerPorts struct{ fakeServers }

func (s sqlServerPorts) Get(ctx context.Context, q store.Querier, id string) (frps.Server, error) {
	out, err := s.fakeServers.Get(ctx, q, id)
	if err != nil {
		return out, err
	}
	err = q.QueryRowContext(ctx, `SELECT bind_port FROM frps_servers WHERE id=?`, id).Scan(&out.BindPort)
	if errors.Is(err, sql.ErrNoRows) {
		err = apierr.NotFound("frps")
	}
	return out, err
}
func concurrently(t *testing.T, f fixture, run func(int, *Module) error) []error {
	t.Helper()
	other, err := store.Open(f.ctx, f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	duplicate := *f.Module
	duplicate.DB = other
	ready := make(chan struct{}, 2)
	start := make(chan struct{})
	results := make(chan error, 2)
	for i, m := range []*Module{f.Module, &duplicate} {
		go func(i int, m *Module) { ready <- struct{}{}; <-start; results <- run(i, m) }(i, m)
	}
	<-ready
	<-ready
	close(start)
	return []error{<-results, <-results}
}
func onlyOne(t *testing.T, results []error, acceptedCodes ...string) {
	t.Helper()
	good := 0
	for _, r := range results {
		if r == nil {
			good++
			continue
		}
		ok := false
		for _, c := range acceptedCodes {
			ok = ok || apierr.From(r).Code == c
		}
		if !ok {
			t.Fatalf("unexpected race error: %v", r)
		}
	}
	if good != 1 {
		t.Fatalf("want one winner, got %d: %v", good, results)
	}
}
func TestConcurrentUpdatesVisitorAndServerClaims(t *testing.T) {
	t.Run("two updates", func(t *testing.T) {
		f := newFixture(t)
		a := create(t, f, request("a", "tcp", "原 A", ptr(9100)))
		b := create(t, f, request("b", "tcp", "原 B", ptr(9101)))
		errs := concurrently(t, f, func(i int, m *Module) error {
			p := tunnelPatch{RemotePort: set(ptr(9102))}
			_, err := m.tunnelMutation(f.ctx, "tunnel.update", []string{a.ID, b.ID}[i], nil, &p)
			return err
		})
		onlyOne(t, errs, "port_conflict")
		var n int
		if err := f.DB.QueryRowContext(f.ctx, `SELECT count(*) FROM tunnels WHERE remote_port=9102`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("persisted=%d err=%v", n, err)
		}
	})
	t.Run("frps patch versus create", func(t *testing.T) {
		f := newFixture(t)
		f.Servers = sqlServerPorts{fakeServers{server: f.server}}
		errs := concurrently(t, f, func(i int, m *Module) error {
			if i == 0 {
				p := request("a", "tcp", "代理", ptr(9100))
				_, err := m.tunnelMutation(f.ctx, "tunnel.create", "", &p, nil)
				return err
			}
			return m.DB.Tx(f.ctx, func(tx *sql.Tx) error {
				p, err := m.Servers.Get(f.ctx, tx, "s")
				if err != nil {
					return err
				}
				p.BindPort = 9100
				if err = m.CheckServerChange(f.ctx, tx, p); err != nil {
					return err
				}
				_, err = tx.ExecContext(f.ctx, `UPDATE frps_servers SET bind_port=9100 WHERE id='s'`)
				return err
			})
		})
		onlyOne(t, errs, "port_reserved", "tunnels_affected")
	})
	t.Run("two visitors", func(t *testing.T) {
		f := newFixture(t)
		r := create(t, f, request("a", "stcp", "私有目标", nil))
		errs := concurrently(t, f, func(i int, m *Module) error {
			v := visitorInput{FrpcID: "b", TunnelID: r.ID, visitorFields: visitorFields{Name: []string{"一", "二"}[i], Enabled: true, BindPort: 9800}}
			_, err := m.visitorMutation(f.ctx, "visitor.create", "", &v, nil)
			return err
		})
		onlyOne(t, errs, "port_conflict")
		var n int
		if err := f.DB.QueryRowContext(f.ctx, `SELECT count(*) FROM visitors WHERE bind_port=9800`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("persisted=%d err=%v", n, err)
		}
	})
}
func TestVisitorAndFRPSOnSameNode(t *testing.T) {
	f := newFixture(t)
	f.server.NodeID = "nb"
	f.Servers = fakeServers{server: f.server}
	r := create(t, f, request("a", "stcp", "私有目标", nil))
	create(t, f, request("a", "tcp", "本机远程端口", ptr(9100)))
	v := visitorInput{FrpcID: "b", TunnelID: r.ID, visitorFields: visitorFields{Name: "本机访问端", Enabled: true, BindAddr: "0.0.0.0", BindPort: f.server.BindPort}}
	_, err := f.visitorMutation(f.ctx, "visitor.create", "", &v, nil)
	expectCode(t, err, "port_reserved")
	v.BindPort = 9100
	_, err = f.visitorMutation(f.ctx, "visitor.create", "", &v, nil)
	expectCode(t, err, "port_conflict")
	v.BindPort = 9101
	if _, err = f.visitorMutation(f.ctx, "visitor.create", "", &v, nil); err != nil {
		t.Fatal(err)
	}
	in := request("a", "tcp", "不能反向占用访问端口", ptr(9101))
	_, err = f.tunnelMutation(f.ctx, "tunnel.create", "", &in, nil)
	expectCode(t, err, "port_conflict")
}

func addPeerServer(t *testing.T, f fixture, nodeID string) frps.Server {
	t.Helper()
	_, err := f.DB.ExecContext(f.ctx, `INSERT INTO instances (id,node_id,kind,name,desired_version,created_at,updated_at) VALUES ('peer',?,'frps','peer','0.72.1',0,0),('c','nb','frpc','client c','0.72.1',0,0)`, nodeID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.DB.ExecContext(f.ctx, `INSERT INTO frps_servers (id,public_host,bind_port,auth_token_enc,created_at,updated_at) VALUES ('peer','peer.example.test',9200,x'00',0,0);
 INSERT INTO frpc_clients (id,node_id,frps_id,created_at,updated_at) VALUES ('c','nb','peer',0,0)`)
	if err != nil {
		t.Fatal(err)
	}
	server := frps.Server{ID: "peer", NodeID: nodeID, BindPort: 9200}
	f.Servers = fakeServers{server: f.server, peers: []frps.Server{server}}
	f.Clients.(fakeClients).clients["c"] = frpc.Client{ID: "c", NodeID: "nb", FrpsID: "peer"}
	return server
}

func TestGroupPreflightAndMismatchScope(t *testing.T) {
	f := newFixture(t)
	a := request("a", "tcp", "A", ptr(9100))
	a.LBGroup = "original"
	ta := create(t, f, a)
	a.FrpcID = "b"
	a.Name = "B"
	tb := create(t, f, a)
	a.FrpcID = "a"
	a.Name = "different"
	a.LBGroup = "other"
	a.RemotePort = ptr(9102)
	create(t, f, a)
	h := request("a", "http", "different type", nil)
	h.LBGroup = "httpgroup"
	create(t, f, h)
	check := func(group string, port int, apply bool) (bool, []conflict) {
		t.Helper()
		b, _ := json.Marshal(object{"frpc_id": ta.FrpcID, "type": ta.Type, "exclude_tunnel_id": ta.ID, "lb_group": group, "remote_port": port, "apply_to_group": apply})
		w := httptest.NewRecorder()
		if err := f.checkTunnel(w, httptest.NewRequest(http.MethodPost, "/tunnels/check", bytes.NewReader(b))); err != nil {
			t.Fatal(err)
		}
		var out struct {
			OK        bool
			Conflicts []conflict
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.OK, out.Conflicts
	}
	ok, cs := check("original", 9101, false)
	if ok || len(cs) != 1 || cs[0].Code != "lb_group_mismatch" || cs[0].TunnelID == nil || *cs[0].TunnelID != tb.ID {
		t.Fatalf("expected original peer mismatch: %+v", cs)
	}
	if ok, cs = check("original", 9101, true); !ok {
		t.Fatalf("group preflight wrongly rejected peers: %+v", cs)
	}
	if ok, cs = check("original", 9102, true); ok || len(cs) != 1 || cs[0].Code != "port_conflict" {
		t.Fatalf("group preflight must check external conflict: %+v", cs)
	}
	for _, group := range []string{"other", "httpgroup"} {
		if ok, cs = check(group, 9101, false); ok || len(cs) != 1 || cs[0].Code != "port_conflict" {
			t.Fatalf("other group/type preflight: %+v", cs)
		}
		_, err := f.tunnelMutation(f.ctx, "tunnel.update", ta.ID, nil, &tunnelPatch{LBGroup: set(group), RemotePort: set(ptr(9101))})
		expectCode(t, err, "port_conflict")
	}
}

func TestGroupTCPRollbackAllocateAndIsolation(t *testing.T) {
	f := newFixture(t)
	addPeerServer(t, f, "na")
	a := request("a", "tcp", "A", ptr(9100))
	a.LBGroup = "same-name"
	ta := create(t, f, a)
	a.FrpcID = "b"
	a.Name = "paused"
	a.Enabled = false
	tb := create(t, f, a)
	a.FrpcID = "c"
	a.Name = "other server"
	a.Enabled = true
	tc := create(t, f, a)
	check := func(id string, port int) {
		t.Helper()
		r, err := getTunnel(f.ctx, f.DB, id)
		if err != nil || r.RemotePort == nil || *r.RemotePort != port {
			t.Fatalf("tunnel %s port != %d (%+v, %v)", id, port, r.RemotePort, err)
		}
	}
	p := tunnelPatch{ApplyToGroup: set(true), RemotePort: set(ptr(9101))}
	f.Audit = fakeAudit{fail: true}
	if _, err := f.tunnelMutation(f.ctx, "tunnel.update", ta.ID, nil, &p); err == nil {
		t.Fatal("expected audit failure")
	}
	check(ta.ID, 9100)
	check(tb.ID, 9100)
	f.Audit = fakeAudit{}
	_, err := f.DB.ExecContext(f.ctx, `CREATE TRIGGER reject_deploy BEFORE INSERT ON test_deploys WHEN NEW.reason='tunnel.update' BEGIN SELECT RAISE(ABORT,'test deploy failure'); END`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.tunnelMutation(f.ctx, "tunnel.update", ta.ID, nil, &p); err == nil {
		t.Fatal("expected deployment registration failure")
	}
	check(ta.ID, 9100)
	check(tb.ID, 9100)
	if _, err = f.DB.ExecContext(f.ctx, `DROP TRIGGER reject_deploy`); err != nil {
		t.Fatal(err)
	}
	if _, err = f.tunnelMutation(f.ctx, "tunnel.update", ta.ID, nil, &p); err != nil {
		t.Fatal(err)
	}
	check(ta.ID, 9101)
	check(tb.ID, 9101)
	check(tc.ID, 9100)
	p.RemotePort = set[*int](nil)
	r, err := f.tunnelMutation(f.ctx, "tunnel.update", ta.ID, nil, &p)
	if err != nil || r.RemotePort == nil || *r.RemotePort == 9101 {
		t.Fatalf("expected one new port: %v %v", r.RemotePort, err)
	}
	check(tb.ID, *r.RemotePort)
	check(tc.ID, 9100)
	var active, other int
	if err = f.DB.QueryRowContext(f.ctx, `SELECT count(CASE WHEN instance_id='a' THEN 1 END),count(CASE WHEN instance_id<>'a' THEN 1 END) FROM test_deploys WHERE reason='tunnel.update'`).Scan(&active, &other); err != nil || active != 2 || other != 0 {
		t.Fatalf("deployment for disabled/other group or rollback leaked: %d %d %v", active, other, err)
	}
}

func TestSiblingFRPSSocketConflicts(t *testing.T) {
	f := newFixture(t)
	peer := addPeerServer(t, f, f.server.NodeID)
	newTunnel := func(typ string, port int) error {
		p := request("a", typ, typ, ptr(port))
		_, err := f.tunnelMutation(f.ctx, "tunnel.create", "", &p, nil)
		return err
	}
	expectCode(t, newTunnel("tcp", peer.BindPort), "port_reserved")
	create(t, f, request("c", "tcp", "peer claim", ptr(9201)))
	expectCode(t, newTunnel("tcp", 9201), "port_conflict")
	if err := newTunnel("udp", 9201); err != nil {
		t.Fatalf("different protocol should not conflict: %v", err)
	}
	proposed := f.server
	proposed.BindPort = 9201
	err := f.DB.Tx(f.ctx, func(tx *sql.Tx) error { return f.CheckServerChange(f.ctx, tx, proposed) })
	expectCode(t, err, "tunnels_affected")
}

func TestCheckPatchUsesEffectiveDraftAndPrioritizesExternalConflict(t *testing.T) {
	f := newFixture(t)
	site := request("a", "http", "Site A", nil)
	site.LBGroup = "web"
	site.Subdomain = ptr("demo")
	site.CustomDomains = nil
	site.Options.Locations = []string{"/old"}
	site.Options.RouteByHTTPUser = "tenant"
	a := create(t, f, site)
	site.FrpcID = "b"
	site.Name = "Site B"
	b := create(t, f, site)
	site.FrpcID = "a"
	site.Name = "external"
	site.LBGroup = ""
	site.Options.Locations = nil
	site.Options.RouteByHTTPUser = ""
	external := create(t, f, site)
	check := func(changes object, edit bool) (bool, []conflict, error) {
		t.Helper()
		changes["frpc_id"] = a.FrpcID
		changes["type"] = a.Type
		if edit {
			changes["exclude_tunnel_id"] = a.ID
		}
		payload, err := json.Marshal(changes)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		if err = f.checkTunnel(w, httptest.NewRequest(http.MethodPost, "/tunnels/check", bytes.NewReader(payload))); err != nil {
			return false, nil, err
		}
		var out struct {
			OK        bool
			Conflicts []conflict
		}
		if err = json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.OK, out.Conflicts, nil
	}
	if ok, cs, err := check(object{"name": "rename only"}, true); err != nil || !ok || len(cs) != 0 {
		t.Fatalf("omitted domain/group/options must be retained: %v %+v %v", ok, cs, err)
	}
	if err := func() error {
		_, err := f.tunnelMutation(f.ctx, "tunnel.update", a.ID, nil, &tunnelPatch{Name: set("rename only")})
		return err
	}(); err != nil {
		t.Fatal(err)
	}
	_, _, err := check(object{"subdomain": nil}, true)
	expectCode(t, err, "validation_failed")
	_, _, err = check(object{"apply_to_group": true}, false)
	expectCode(t, err, "validation_failed")
	for _, group := range []string{"", "different"} {
		_, _, err = check(object{"apply_to_group": true, "lb_group": group}, true)
		expectCode(t, err, "validation_failed")
	}
	_, _, err = check(object{"options": object{}, "locations": []string{"/legacy"}}, true)
	expectCode(t, err, "validation_failed")
	checkIDs := func(cs []conflict, want map[string]string) {
		t.Helper()
		got := map[string]string{}
		for _, c := range cs {
			if c.TunnelID != nil {
				got[*c.TunnelID] = c.Code
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got conflicts %v, want %v", got, want)
		}
	}
	ok, cs, err := check(object{"options": object{}}, true)
	if err != nil || ok {
		t.Fatalf("empty options must replace and clear route fields: %v %v", ok, err)
	}
	checkIDs(cs, map[string]string{b.ID: "lb_group_mismatch", external.ID: "domain_conflict"})
	patch := tunnelPatch{Options: set(options{})}
	_, err = f.tunnelMutation(f.ctx, "tunnel.update", a.ID, nil, &patch)
	expectCode(t, err, "domain_conflict")
	// Exercise both orders independently of generated database IDs.
	expectCode(t, conflictError([]conflict{{Code: "lb_group_mismatch"}, {Code: "domain_conflict"}}), "domain_conflict")
	expectCode(t, conflictError([]conflict{{Code: "domain_conflict"}, {Code: "lb_group_mismatch"}}), "domain_conflict")
	ok, cs, err = check(object{"options": object{}, "apply_to_group": true}, true)
	if err != nil || ok {
		t.Fatalf("group apply must still reject external conflicts: %v %v", ok, err)
	}
	checkIDs(cs, map[string]string{external.ID: "domain_conflict"})
}

func TestDisableOnlyBypassesExistingTunnelConflicts(t *testing.T) {
	f := newFixture(t)
	tcp := create(t, f, request("a", "tcp", "Existing port", ptr(9100)))
	web := create(t, f, request("b", "http", "Existing domain", nil))
	proposed := f.server
	proposed.AllowPorts = []frps.PortRange{{Start: 9200, End: 9300}}
	proposed.SubdomainHost = "example.test"
	f.Servers = fakeServers{server: proposed}

	// A patch that also changes a configuration field still validates the port.
	mixed := tunnelPatch{Enabled: set(false), Name: set("Changed name")}
	_, err := f.tunnelMutation(f.ctx, "tunnel.update", tcp.ID, nil, &mixed)
	expectCode(t, err, "port_not_allowed")

	r := httptest.NewRequest(http.MethodPatch, "/tunnels/"+tcp.ID, bytes.NewBufferString(`{"enabled":false}`))
	r.SetPathValue("id", tcp.ID)
	if err := f.patchTunnel(httptest.NewRecorder(), r); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(batchRequest{Action: "disable", IDs: []string{web.ID}})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	if err := f.batchTunnels(w, httptest.NewRequest(http.MethodPost, "/tunnels/batch", bytes.NewReader(payload))); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Succeeded []string
		Failed    []batchFailure
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || !reflect.DeepEqual(got.Succeeded, []string{web.ID}) || len(got.Failed) != 0 {
		t.Fatalf("batch disable result: %s, %v", w.Body, err)
	}

	reenable := tunnelPatch{Enabled: set(true)}
	for _, case_ := range []struct{ id, code string }{{tcp.ID, "port_not_allowed"}, {web.ID, "domain_not_allowed"}} {
		_, err := f.tunnelMutation(f.ctx, "tunnel.update", case_.id, nil, &reenable)
		expectCode(t, err, case_.code)
		disabled, err := getTunnel(f.ctx, f.DB, case_.id)
		if err != nil || disabled.Enabled {
			t.Fatalf("tunnel %s must remain disabled: %v", case_.id, err)
		}
	}
	var registered int
	if err := f.DB.QueryRowContext(f.ctx, `SELECT count(*) FROM test_deploys WHERE reason IN ('tunnel.update','tunnel.disable')`).Scan(&registered); err != nil || registered != 2 {
		t.Fatalf("wanted deploy for both disables, got %d: %v", registered, err)
	}
}
