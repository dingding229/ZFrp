package tunnel

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/frpc"
	"github.com/dingding229/ZFrp/backend/internal/frps"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

type fakeServers struct {
	frps.Service
	server frps.Server
	peers  []frps.Server
}

func (s fakeServers) Get(_ context.Context, _ store.Querier, id string) (frps.Server, error) {
	if id == s.server.ID {
		return s.server, nil
	}
	for _, p := range s.peers {
		if p.ID == id {
			return p, nil
		}
	}
	return frps.Server{}, apierr.NotFound("frps")
}
func (s fakeServers) ListByNode(_ context.Context, _ store.Querier, id string) ([]frps.Server, error) {
	var out []frps.Server
	if s.server.NodeID == id {
		out = append(out, s.server)
	}
	for _, p := range s.peers {
		if p.NodeID == id {
			out = append(out, p)
		}
	}
	return out, nil
}

func (fakeServers) RegisterTunnelChecker(frps.TunnelChecker) {}

type fakeClients struct {
	frpc.Service
	clients map[string]frpc.Client
}

func (c fakeClients) Get(_ context.Context, _ store.Querier, id string) (frpc.Client, error) {
	x, ok := c.clients[id]
	if !ok {
		return x, apierr.NotFound("frpc")
	}
	return x, nil
}
func (c fakeClients) List(context.Context) ([]frpc.Client, error) {
	out := []frpc.Client{}
	for _, v := range c.clients {
		out = append(out, v)
	}
	return out, nil
}

func (c fakeClients) StatusClientIDs(_ context.Context, q store.Querier, nodeID string) ([]string, error) {
	if _, ok := q.(*sql.Tx); !ok {
		return nil, errors.New("client membership lookup is not transactional")
	}
	var ids []string
	for id, v := range c.clients {
		if v.NodeID == nodeID {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

type fakeInstances struct {
	instance.Service
	clients fakeClients
}

func (f fakeInstances) RequestDeploy(ctx context.Context, q store.Querier, id, reason string) error {
	_, err := q.ExecContext(ctx, `INSERT INTO test_deploys (instance_id,reason) VALUES (?,?)`, id, reason)
	return err
}
func (f fakeInstances) Get(ctx context.Context, id string) (instance.Instance, error) {
	c, err := f.clients.Get(ctx, nil, id)
	return instance.Instance{ID: c.ID, NodeID: c.NodeID, Name: c.Name, NodeName: c.NodeID, Sync: instance.Sync{Status: "pending"}}, err
}

func (f fakeInstances) Lookup(ctx context.Context, q store.Querier, id string) (instance.Instance, error) {
	if _, ok := q.(*sql.Tx); !ok {
		return instance.Instance{}, errors.New("status lookup is not transactional")
	}
	i, err := f.Get(ctx, id)
	if err != nil {
		return i, err
	}
	err = q.QueryRowContext(ctx, `SELECT status,latest,applied FROM test_sync WHERE id=?`, id).Scan(&i.Sync.Status, &i.Sync.LatestRevision, &i.Sync.AppliedRevision)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return i, err
}

type fakeAudit struct{ fail bool }

func (a fakeAudit) Record(ctx context.Context, q store.Querier, e auth.AuditEntry) error {
	if a.fail {
		return errors.New("audit unavailable")
	}
	detail, err := json.Marshal(e.Detail)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `INSERT INTO test_audits (action,target,detail) VALUES (?,?,?)`, e.Action, e.TargetID, string(detail))
	return err
}

type fixture struct {
	*Module
	path   string
	ctx    context.Context
	server frps.Server
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "test.db")
	db, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err = db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, `
 INSERT INTO nodes (id,name,role,created_at,updated_at) VALUES ('ns','服务端','frps',0,0),('na','甲','frpc',0,0),('nb','乙','frpc',0,0);
 INSERT INTO instances (id,node_id,kind,name,desired_version,created_at,updated_at) VALUES
 ('s','ns','frps','srv','0.72.1',0,0),('a','na','frpc','客户甲','0.72.1',0,0),('b','nb','frpc','客户乙','0.72.1',0,0);
 INSERT INTO frps_servers (id,public_host,bind_port,auth_token_enc,created_at,updated_at) VALUES ('s','frps.example.test',7000,x'00',0,0);
 INSERT INTO frpc_clients (id,node_id,frps_id,created_at,updated_at) VALUES ('a','na','s',0,0),('b','nb','s',0,0);
 CREATE TABLE test_deploys (instance_id TEXT NOT NULL, reason TEXT NOT NULL);
 CREATE TABLE test_audits (action TEXT NOT NULL, target TEXT NOT NULL,detail TEXT NOT NULL);
 CREATE TABLE test_sync (id TEXT PRIMARY KEY,status TEXT NOT NULL,latest INTEGER NOT NULL,applied INTEGER NOT NULL);`)
	if err != nil {
		t.Fatal(err)
	}
	box, err := secret.NewBox(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	srv := frps.Server{ID: "s", NodeID: "ns", Name: "服务端", PublicHost: "frps.example.test", BindPort: 7000, KCPBindPort: 7001, QUICBindPort: 7002, VhostHTTPPort: 8080, VhostHTTPSPort: 8443, TCPMuxConnectPort: 8000, SubdomainHost: "sub.example.test", AllowPorts: []frps.PortRange{{Start: 7000, End: 9999}}}
	clients := fakeClients{clients: map[string]frpc.Client{"a": {ID: "a", FrpsID: "s", NodeID: "na", Name: "客户甲"}, "b": {ID: "b", FrpsID: "s", NodeID: "nb", Name: "客户乙"}}}
	mod := New(Deps{DB: db, Secrets: box, Servers: fakeServers{server: srv}, Clients: clients, Instances: fakeInstances{clients: clients}, Audit: fakeAudit{}})
	return fixture{mod, path, ctx, srv}
}
func ptr[T any](x T) *T { return &x }
func request(client, typ, name string, remote *int) tunnelInput {
	in := tunnelInput{FrpcID: client, Type: typ, fields: fields{Name: name, Enabled: true, LocalPort: ptr(9010), RemotePort: remote}}
	if isDomain(typ) {
		in.CustomDomains = []string{typ + ".example.test"}
	}
	return in
}
func create(t *testing.T, f fixture, in tunnelInput) tunnelRow {
	t.Helper()
	r, err := f.tunnelMutation(f.ctx, "tunnel.create", "", &in, nil)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func expectCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil || apierr.From(err).Code != code {
		t.Fatalf("want %s, got %v", code, err)
	}
}

func TestConcurrentPortClaims(t *testing.T) {
	for _, cases := range [][2]string{{"", ""}, {"a", "b"}, {"", "a"}} {
		t.Run(fmt.Sprintf("groups=%q,%q", cases[0], cases[1]), func(t *testing.T) {
			f := newFixture(t)
			other, err := store.Open(f.ctx, f.path)
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			f2 := *f.Module
			f2.DB = other
			start := make(chan struct{})
			ready := make(chan struct{}, 2)
			result := make(chan error, 2)
			for i, m := range []*Module{f.Module, &f2} {
				go func(i int, m *Module) {
					in := request([]string{"a", "b"}[i], "tcp", fmt.Sprint(i), ptr(9000))
					in.LBGroup = cases[i]
					ready <- struct{}{}
					<-start
					_, err := m.tunnelMutation(f.ctx, "tunnel.create", "", &in, nil)
					result <- err
				}(i, m)
			}
			<-ready
			<-ready
			close(start)
			successes := 0
			for range 2 {
				if err := <-result; err == nil {
					successes++
				} else {
					expectCode(t, err, "port_conflict")
				}
			}
			var count int
			if err := f.DB.QueryRowContext(f.ctx, `SELECT count(*) FROM tunnels WHERE remote_port=9000`).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 1 || successes != 1 {
				t.Fatalf("persisted=%d, successes=%d", count, successes)
			}
		})
	}
}

func TestConflictCodesAndGrouping(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct {
		typ  string
		port int
		code string
	}{{"tcp", 7000, "port_reserved"}, {"udp", 7001, "port_reserved"}, {"udp", 7002, "port_reserved"}, {"tcp", 8080, "port_reserved"}, {"tcp", 6999, "port_not_allowed"}} {
		in := request("a", c.typ, "冲突", ptr(c.port))
		_, err := f.tunnelMutation(f.ctx, "tunnel.create", "", &in, nil)
		expectCode(t, err, c.code)
	}
	create(t, f, request("a", "udp", "不同协议可共用", ptr(7000)))
	a := request("a", "tcp", "组一", ptr(9990))
	a.LBGroup = "one"
	a.Secrets.LBGroupKey = fieldPatch[string]{true, "same-key"}
	a.Enabled = false
	row := create(t, f, a)
	b := request("b", "tcp", "组二", nil)
	b.LBGroup = a.LBGroup
	b.Secrets = a.Secrets
	if got := create(t, f, b); *got.RemotePort != *row.RemotePort {
		t.Fatalf("group did not reuse port: %+v", got)
	}
	b.Name = "组二改密钥"
	b.Secrets.LBGroupKey = fieldPatch[string]{true, "wrong"}
	_, err := f.tunnelMutation(f.ctx, "tunnel.create", "", &b, nil)
	expectCode(t, err, "port_conflict")
	b.Secrets = a.Secrets
	b.RemotePort = ptr(9991)
	_, err = f.tunnelMutation(f.ctx, "tunnel.create", "", &b, nil)
	expectCode(t, err, "port_conflict")
	h := request("a", "http", "站点", nil)
	h.Options.Locations = []string{"/api"}
	h.CustomDomains = []string{"Site.EXAMPLE.test."}
	create(t, f, h)
	h.FrpcID = "b"
	h.Name = "另一个路径"
	h.Options.Locations = []string{"/api/v2"}
	create(t, f, h)
	h.Name = "冲突路径"
	h.Options.Locations = []string{"/api"}
	_, err = f.tunnelMutation(f.ctx, "tunnel.create", "", &h, nil)
	expectCode(t, err, "domain_conflict")
	h.Options.RouteByHTTPUser = "tenant"
	h.Name = "按用户路由"
	create(t, f, h)
	h.CustomDomains = []string{"claimed.sub.example.test"}
	_, err = f.tunnelMutation(f.ctx, "tunnel.create", "", &h, nil)
	expectCode(t, err, "domain_not_allowed")
	tls := request("a", "https", "HTTPS 组", nil)
	tls.LBGroup = "tls-group"
	tls.Secrets.LBGroupKey = fieldPatch[string]{true, "tls-key"}
	create(t, f, tls)
	tls.FrpcID = "b"
	create(t, f, tls)
	tls.Name = "HTTPS 组的第二域名"
	tls.CustomDomains = []string{"other.example.test"}
	_, err = f.tunnelMutation(f.ctx, "tunnel.create", "", &tls, nil)
	expectCode(t, err, "domain_conflict")

	proposed := f.server
	proposed.AllowPorts = []frps.PortRange{{Start: 8000, End: 8100}}
	err = f.DB.Tx(f.ctx, func(tx *sql.Tx) error { return f.CheckServerChange(f.ctx, tx, proposed) })
	expectCode(t, err, "tunnels_affected")
	if len(apierr.From(err).Fields) == 0 {
		t.Fatal("missing affected IDs")
	}
}

func TestRenameSecretsVisitorCascadeAndAtomicRollback(t *testing.T) {
	f := newFixture(t)
	in := request("a", "stcp", "原名称", nil)
	in.Secrets.SecretKey = fieldPatch[string]{true, "test-private-key"}
	original := create(t, f, in)
	vi := visitorInput{FrpcID: "b", TunnelID: original.ID, visitorFields: visitorFields{Name: "访问端", Enabled: true, BindPort: 9200}}
	v, err := f.visitorMutation(f.ctx, "visitor.create", "", &vi, nil)
	if err != nil {
		t.Fatal(err)
	}
	before, err := f.ProxiesFor(f.ctx, f.DB, "a")
	if err != nil {
		t.Fatal(err)
	}
	p := tunnelPatch{Name: fieldPatch[string]{true, "新名称"}, Remark: fieldPatch[string]{true, "说明"}}
	if _, err = f.tunnelMutation(f.ctx, "tunnel.update", original.ID, nil, &p); err != nil {
		t.Fatal(err)
	}
	after, err := f.ProxiesFor(f.ctx, f.DB, "a")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatal("display-only edit changed config")
	}
	var n int
	if err = f.DB.QueryRowContext(f.ctx, `SELECT count(*) FROM test_deploys WHERE reason='tunnel.update'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rename requested deployment: %d %v", n, err)
	}
	changeBackend := tunnelPatch{LocalPort: fieldPatch[*int]{true, ptr(9020)}}
	if _, err = f.tunnelMutation(f.ctx, "tunnel.update", original.ID, nil, &changeBackend); err != nil {
		t.Fatal(err)
	}
	if err = f.DB.QueryRowContext(f.ctx, `SELECT count(DISTINCT instance_id) FROM test_deploys WHERE reason='tunnel.update' AND instance_id IN ('a','b')`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("update did not register deployment for both frpc: %d %v", n, err)
	}

	sub := *f.Module
	sub.Audit = fakeAudit{fail: true}
	if _, err = sub.tunnelMutation(f.ctx, "tunnel.delete", original.ID, nil, nil); err == nil {
		t.Fatal("delete should roll back on failed audit")
	}
	if _, err = getVisitor(f.ctx, f.DB, v.ID); err != nil {
		t.Fatal("visitor deleted despite rollback", err)
	}
	if _, err = f.tunnelMutation(f.ctx, "tunnel.delete", original.ID, nil, nil); err != nil {
		t.Fatal(err)
	}
	_, err = getVisitor(f.ctx, f.DB, v.ID)
	expectCode(t, err, "not_found")
	logs, err := f.DB.QueryContext(f.ctx, `SELECT instance_id FROM test_deploys WHERE reason='tunnel.delete' ORDER BY instance_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	var clients []string
	for logs.Next() {
		var id string
		if err = logs.Scan(&id); err != nil {
			t.Fatal(err)
		}
		clients = append(clients, id)
	}
	if !reflect.DeepEqual(clients, []string{"a", "b"}) {
		t.Fatalf("cascaded deployment: %v", clients)
	}
	var detail string
	if err := f.DB.QueryRowContext(f.ctx, `SELECT detail FROM test_audits WHERE action='tunnel.delete' AND target=?`, original.ID).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detail, "新名称") || !strings.Contains(detail, "stcp") || strings.Contains(detail, "test-private-key") {
		t.Fatalf("unexpected audit detail %s", detail)
	}

}

func TestHTTPHeadersWriteOnlyAndCheckDoesNotReserve(t *testing.T) {
	f := newFixture(t)
	send := func(path, body string, h func(http.ResponseWriter, *http.Request) error) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		w := httptest.NewRecorder()
		if err := h(w, r); err != nil {
			t.Fatal(err)
		}
		return w
	}
	check := send("/tunnels/check", `{"frpc_id":"a","type":"tcp","remote_port":9100}`, f.checkTunnel)
	if !strings.Contains(check.Body.String(), `"ok":true`) {
		t.Fatal(check.Body.String())
	}
	create(t, f, request("a", "tcp", "端口未被保留", ptr(9100)))
	w := send("/tunnels", `{"frpc_id":"a","type":"http","name":"HTTP","local_port":9010,"custom_domains":["example.test"],"secrets":{"request_headers":{"Authorization":"secret-header-value","X-Delete":"secret-delete-value"},"response_headers":{"X-Token":"secret-response-value"}}}`, f.createTunnel)
	var view struct {
		ID          string      `json:"id"`
		HeaderNames headerNames `json:"header_names"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if w.Code != 201 || strings.Contains(w.Body.String(), "secret-") || !strings.Contains(w.Body.String(), "Authorization") || !strings.Contains(w.Body.String(), `"traffic_today":null`) {
		t.Fatalf("unexpected public response: %s", w.Body.String())
	}
	var public string
	var sealed []byte
	if err := f.DB.QueryRowContext(f.ctx, `SELECT options,secrets_enc FROM tunnels WHERE id=?`, view.ID).Scan(&public, &sealed); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(public, "secret-") || bytes.Contains(sealed, []byte("secret-")) || len(sealed) == 0 {
		t.Fatal("header values are not only stored in ciphertext")
	}
	cfg, err := f.ProxiesFor(f.ctx, f.DB, "a")
	if err != nil {
		t.Fatal(err)
	}
	cfgJSON, _ := json.Marshal(cfg)
	if !bytes.Contains(cfgJSON, []byte("secret-header-value")) {
		t.Fatal("authorized frpc config did not receive header")
	}
	if !reflect.DeepEqual(view.HeaderNames.Request, []string{"Authorization", "X-Delete"}) || !reflect.DeepEqual(view.HeaderNames.Response, []string{"X-Token"}) || view.HeaderNames.PluginRequest == nil {
		t.Fatalf("wrong header_names: %+v", view.HeaderNames)
	}
	patch := func(body string) (tunnelView, error) {
		r := httptest.NewRequest(http.MethodPatch, "/tunnels/"+view.ID, strings.NewReader(body))
		r.SetPathValue("id", view.ID)
		out := httptest.NewRecorder()
		err := f.patchTunnel(out, r)
		var response tunnelView
		if err == nil {
			if err = json.Unmarshal(out.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
		}
		return response, err
	}
	_, err = patch(`{"options":{"request_headers":{"X-Bad":"legacy"}}}`)
	expectCode(t, err, "bad_request")
	_, err = patch(`{"secrets":{"request_headers":{"x-dupe":"one","X-Dupe":"two"}}}`)
	expectCode(t, err, "validation_failed")
	patched, err := patch(`{"secrets":{"request_headers":{"x-delete":null,"x-new":"secret-added"}}}`)
	if err != nil || !reflect.DeepEqual(patched.HeaderNames.Request, []string{"Authorization", "X-New"}) || !reflect.DeepEqual(patched.HeaderNames.Response, []string{"X-Token"}) {
		t.Fatalf("per-header patch: %+v, %v", patched.HeaderNames, err)
	}
	cfg, err = f.ProxiesFor(f.ctx, f.DB, "a")
	if err != nil {
		t.Fatal(err)
	}
	cfgJSON, _ = json.Marshal(cfg)
	for _, value := range []string{"secret-added", "secret-header-value", "secret-response-value"} {
		if !bytes.Contains(cfgJSON, []byte(value)) {
			t.Fatalf("expected configured value %q", value)
		}
	}
	if bytes.Contains(cfgJSON, []byte("secret-delete-value")) {
		t.Fatal("null did not remove the header")
	}

}

func TestReportsUseAppliedRevisionNotDeviceClock(t *testing.T) {
	f := newFixture(t)
	row := create(t, f, request("a", "tcp", "代理", ptr(9070)))
	unchanged := create(t, f, request("a", "tcp", "未修改", ptr(9080)))
	report := protocol.InstanceReport{InstanceID: "a", Kind: protocol.KindFRPC, State: protocol.StateRunning, AppliedRevision: 1, Proxies: []protocol.ProxyStatus{{Name: row.ID, Type: "tcp", Status: "running"}, {Name: unchanged.ID, Type: "tcp", Status: "running"}}}
	setSync := func(status string, latest, applied int) {
		t.Helper()
		_, err := f.DB.ExecContext(f.ctx, `INSERT INTO test_sync VALUES ('a',?,?,?) ON CONFLICT(id) DO UPDATE SET status=excluded.status,latest=excluded.latest,applied=excluded.applied`, status, latest, applied)
		if err != nil {
			t.Fatal(err)
		}
	}
	read := func(want string) {
		t.Helper()
		r, err := getTunnel(f.ctx, f.DB, row.ID)
		if err != nil || r.Status != want {
			t.Fatalf("status=%s err=%v want=%s", r.Status, err, want)
		}
		if strings.Contains(r.StatusError, "not-public") {
			t.Fatal("raw diagnostic leaked")
		}
	}
	readUnchanged := func(want string) {
		t.Helper()
		r, err := getTunnel(f.ctx, f.DB, unchanged.ID)
		if err != nil || r.Status != want {
			t.Fatalf("unmodified tunnel status=%s err=%v want=%s", r.Status, err, want)
		}
	}

	send := func(node string, at time.Time, r protocol.InstanceReport) {
		t.Helper()
		e, err := protocol.NewEnvelope("status", protocol.TypeInstanceStatus, "", protocol.InstanceStatus{Instances: []protocol.InstanceReport{r}})
		if err != nil {
			t.Fatal(err)
		}
		e.SentAt = at
		if err := f.handleStatus(f.ctx, node, e); err != nil {
			t.Fatal(err)
		}
	}
	later := time.Now().Add(24 * time.Hour)
	setSync("synced", 1, 1)
	send("nb", later, report)
	read("waiting")
	send("na", later, report)
	read("running")
	port := tunnelPatch{RemotePort: fieldPatch[*int]{true, ptr(9071)}}
	if _, err := f.tunnelMutation(f.ctx, "tunnel.update", row.ID, nil, &port); err != nil {
		t.Fatal(err)
	}
	read("waiting")
	setSync("pending", 1, 1)
	report.Proxies[1].Status = "check failed"
	send("na", later.Add(time.Minute), report)
	read("waiting") // queued but not assigned
	readUnchanged("error")
	setSync("failed", 2, 1)
	report.State = protocol.StateStopped
	send("na", later, report)
	read("offline")
	readUnchanged("offline")
	report.State = protocol.StateRunning
	report.Proxies[1].Status = "running"
	send("na", later.Add(-time.Hour), report)
	read("waiting")          // the process is up, but the old revision does not prove A is running
	readUnchanged("running") // rollback retains old proxy; only B recovers

	setSync("synced", 2, 2)
	report.AppliedRevision = 2
	send("na", later.Add(-24*time.Hour), report)
	read("running") // NTP stepped backwards
	report.Proxies[0].Error = "port already used not-public"
	report.AppliedRevision = 1
	send("na", later.Add(48*time.Hour), report)
	read("running") // a late old revision must not override
	report.AppliedRevision = 2
	send("na", later.Add(-25*time.Hour), report)
	read("error") // same revision can change health despite clock rollback
	r, err := getTunnel(f.ctx, f.DB, row.ID)
	if err != nil || !strings.Contains(r.StatusError, "端口") {
		t.Fatalf("safe diagnostic: %v %s", err, r.StatusError)
	}
	if err := f.applyStatus(f.ctx, "na", protocol.InstanceStatus{Full: true}); err != nil {
		t.Fatal(err)
	}
	read("offline")
	report.Proxies[0].Error = ""
	report.Proxies[0].Status = "running"
	if err := f.onConnect(f.ctx, "na", protocol.Hello{Instances: []protocol.InstanceReport{report}}); err != nil {
		t.Fatal(err)
	}
	read("running") // restart/reconnect needs no clock baseline
	report.Proxies[0].Status = "check failed"
	send("na", later.Add(-26*time.Hour), report)
	read("error")
	if _, err := f.tunnelMutation(f.ctx, "tunnel.update", row.ID, nil, &tunnelPatch{RemotePort: set(ptr(9072))}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tunnelMutation(f.ctx, "tunnel.update", row.ID, nil, &port); err != nil {
		t.Fatal(err)
	}
	report.Proxies[0].Status = "running"
	send("na", later, report)
	read("running") // edit reverted before dispatch; revision 2 is confirmed by synced
	setSync("pending", 2, 2)
	report.Proxies[0].Status = "check failed"
	send("na", later, report)
	read("error") // confirmed fallback remains usable for later pending edits elsewhere

}

func TestBatchPartialAndVisitorBindClaims(t *testing.T) {
	f := newFixture(t)
	a := create(t, f, request("a", "stcp", "目标", nil))
	b := create(t, f, request("a", "sudp", "UDP 目标", nil))
	v := visitorInput{FrpcID: "b", TunnelID: a.ID, visitorFields: visitorFields{Name: "TCP", Enabled: true, BindAddr: "0.0.0.0", BindPort: 9800}}
	if _, err := f.visitorMutation(f.ctx, "visitor.create", "", &v, nil); err != nil {
		t.Fatal(err)
	}
	v.Name = "TCP 同端口"
	v.BindAddr = "127.0.0.1"
	_, err := f.visitorMutation(f.ctx, "visitor.create", "", &v, nil)
	expectCode(t, err, "port_conflict")
	v.Name = "UDP 同端口"
	v.TunnelID = b.ID
	if _, err := f.visitorMutation(f.ctx, "visitor.create", "", &v, nil); err != nil {
		t.Fatalf("TCP/UDP binds should coexist: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/tunnels/batch", strings.NewReader(`{"action":"disable","ids":["`+a.ID+`","missing","`+b.ID+`"]}`))
	w := httptest.NewRecorder()
	if err := f.batchTunnels(w, req); err != nil {
		t.Fatal(err)
	}
	var result struct {
		Succeeded []string       `json:"succeeded"`
		Failed    []batchFailure `json:"failed"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(result.Succeeded, []string{a.ID, b.ID}) || len(result.Failed) != 1 || result.Failed[0].Code != "not_found" {
		t.Fatalf("unexpected partial result %+v", result)
	}
	cfg, err := f.ProxiesFor(f.ctx, f.DB, "b")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Visitors) != 0 {
		t.Fatal("disabled target still rendered visitors")
	}
}

func TestSingleTunnelTrafficTodayResponses(t *testing.T) {
	f := newFixture(t)
	var ids []string
	var failLookup bool
	f.RegisterTrafficToday(func(_ context.Context, got []string) (map[string]*TrafficAmount, error) {
		if len(got) != 1 {
			t.Fatalf("single response must look up one tunnel, got %v", got)
		}
		ids = append(ids, got[0])
		amounts := map[string]*TrafficAmount{got[0]: {In: 0, Out: 7}}
		if failLookup {
			return amounts, errors.New("statistics unavailable")
		}
		return amounts, nil
	})
	check := func(method, id, body string, handler func(http.ResponseWriter, *http.Request) error, status int) tunnelView {
		t.Helper()
		r := httptest.NewRequest(method, "/tunnels/"+id, strings.NewReader(body))
		r.SetPathValue("id", id)
		w := httptest.NewRecorder()
		if err := handler(w, r); err != nil {
			t.Fatal(err)
		}
		var out tunnelView
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != status {
			t.Fatalf("%s: HTTP %d, %s (%v)", method, w.Code, w.Body.String(), err)
		}
		if failLookup {
			if !strings.Contains(w.Body.String(), `"traffic_today":null`) {
				t.Fatalf("lookup failure did not preserve null: %s", w.Body.String())
			}
		} else if out.TrafficToday == nil || *out.TrafficToday != (TrafficAmount{Out: 7}) {
			t.Fatalf("%s: traffic_today=%+v", method, out.TrafficToday)
		}
		return out
	}
	created := check(http.MethodPost, "", `{"frpc_id":"a","type":"tcp","name":"tcp","local_port":9010,"remote_port":9132}`, f.createTunnel, 201)
	check(http.MethodGet, created.ID, "", f.getTunnel, 200)
	check(http.MethodPatch, created.ID, `{"name":"rename"}`, f.patchTunnel, 200)
	failLookup = true
	check(http.MethodGet, created.ID, "", f.getTunnel, 200)
	if !reflect.DeepEqual(ids, []string{created.ID, created.ID, created.ID, created.ID}) {
		t.Fatalf("wrong lookup IDs: %v", ids)
	}
}
