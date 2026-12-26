package configimport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/frpc"
	"github.com/dingding229/ZFrp/backend/internal/frps"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/store"
	"github.com/dingding229/ZFrp/backend/internal/tunnel"
)

func TestFormatsAndProxyKinds(t *testing.T) {
	for _, f := range []struct{ format, server, client string }{
		{"toml", "bindPort = 7000\nauth.token = \"test-token-frps-01\"", "serverAddr = \"relay.test\"\n[[proxies]]\nname = \"ssh\"\nlocalPort = 22\nremotePort = 6200"},
		{"yaml", "bindPort: 7000\nauth:\n  token: test-token-frps-01", "serverAddr: relay.test\nproxies:\n  - name: ssh\n    localPort: 22\n    remotePort: 6200"},
		{"json", `{"bindPort":7000,"auth":{"token":"test-token-frps-01"}}`, `{"serverAddr":"relay.test","proxies":[{"name":"ssh","localPort":22,"remotePort":6200}]}`},
		{"ini", "[common]\nbind_port=7000\ntoken=test-token-frps-01", "[common]\nserver_addr=relay.test\n[ssh]\nlocal_port=22\nremote_port=6200"},
	} {
		t.Run(f.format, func(t *testing.T) {
			p := interpret(request{Content: f.server})
			if p.blocked() || p.Kind != "frps" || p.Format != f.format || p.Instance.Fields["bind_port"] != 7000 || p.token != "test-token-frps-01" {
				t.Fatalf("frps mapping: %#v", p.Issues)
			}
			p = interpret(request{Content: f.client})
			if p.blocked() || p.Kind != "frpc" || p.Format != f.format || len(p.Tunnels) != 1 || p.Tunnels[0].Fields["remote_port"] != 6200 || !p.Tunnels[0].Importable {
				t.Fatalf("frpc mapping: %#v", p.Issues)
			}
		})
	}
	var cfg strings.Builder
	cfg.WriteString("serverAddr = \"relay.test\"\n")
	for i, typ := range []string{"tcp", "udp", "http", "https", "tcpmux", "stcp", "sudp", "xtcp"} {
		fmt.Fprintf(&cfg, "[[proxies]]\nname = \"%s\"\ntype = \"%s\"\nlocalIP = \"127.0.0.1\"\nlocalPort = %d\n", typ, typ, 8000+i)
		switch typ {
		case "tcp", "udp":
			fmt.Fprintf(&cfg, "remotePort = %d\n", 8400+i)
		case "http", "https", "tcpmux":
			fmt.Fprintf(&cfg, "customDomains = [\"%s.test\"]\n", typ)
		default:
			cfg.WriteString("secretKey = \"private-test-key\"\n")
		}
	}
	p := interpret(request{Content: cfg.String()})
	if len(p.Tunnels) != 8 || p.blocked() {
		t.Fatalf("proxy coverage: %v", p.Issues)
	}
	for _, e := range p.Tunnels {
		if !e.Importable || e.Fields["type"] != e.Fields["name"] {
			t.Fatal("proxy mapping failed", e.Index)
		}
	}
	f := fixture(t)
	f.expect("confirm", request{Content: `{"bindPort":7000,"vhostHTTPPort":8080,"vhostHTTPSPort":8443,"tcpmuxHTTPConnectPort":8111}`, NodeID: "s", PublicHost: "relay.test"}, 201)
	picks := []selection{}
	for i := range 8 {
		picks = append(picks, selection{Index: &i})
	}
	f.expect("confirm", request{Content: cfg.String(), NodeID: "c", Tunnels: &picks}, 201)
	if n := f.count("tunnels"); n != 8 {
		t.Fatalf("expected all eight proxy types in storage; got %d", n)
	}
}

func TestDangerousInput(t *testing.T) {
	for _, x := range []struct{ format, content, code string }{
		{"toml", `bindPort = {{ .Envs.TEST_SECRET }}`, "template_unsupported"},
		{"toml", "x=" + strings.Repeat("[", maxDepth+2) + "0" + strings.Repeat("]", maxDepth+2), "complexity_limit"},
		{"json", `{"proxies":` + strings.Repeat("[", maxDepth+3) + "0" + strings.Repeat("]", maxDepth+3) + "}", "complexity_limit"},
		{"yaml", "serverAddr: test\nx: " + strings.Repeat("[", maxDepth+3) + "0" + strings.Repeat("]", maxDepth+3), "complexity_limit"},
		{"yaml", "serverAddr: relay.test\nx: &a [abc]\ny: [*a, *a]", "yaml_alias_unsupported"},
		{"yaml", "serverAddr: relay.test\n---\nserverAddr: other.test", "invalid_syntax"},
		{"json", `{"bindPort":7000,"bindPort":8000}`, "duplicate_field"},
		{"ini", "[common]\nbind_port=7000\nbind_port=8000", "duplicate_field"},
	} {
		t.Run(x.format+"/"+x.code, func(t *testing.T) {
			p := interpret(request{Format: x.format, Content: x.content})
			if !p.blocked() || len(p.Issues) == 0 || p.Issues[0].Code != x.code {
				t.Fatalf("issues: %v", p.Issues)
			}
		})
	}
	cfg := `{"serverAddr":"relay.test","includes":["/nonexistent/unique-include-path"],"auth":{"tokenSource":{"type":"file","file":{"path":"/nonexistent/unique-token-path"}}},"transport":{"tls":{"certFile":"/nonexistent/unique-cert-path"}}}`
	p := interpret(request{Content: cfg})
	b, _ := json.Marshal(p)
	if p.blocked() || !bytes.Contains(b, []byte("includes")) || !bytes.Contains(b, []byte("tokenSource")) || !bytes.Contains(b, []byte("transport.tls")) || bytes.Contains(b, []byte("/nonexistent/")) {
		t.Fatalf("unsafe path handling: %s", b)
	}
	f := fixture(t)
	f.expect("preview", request{Content: strings.Repeat("x", maxContent+1)}, 413)
	p = interpret(request{Content: "{\"proxies\":[" + strings.Repeat("{},", maxEntries) + "{}]}"})
	if !p.blocked() || !p.unsafe {
		t.Fatal("entries limit not enforced")
	}
}

type testAuditor struct {
	delegate auth.Auditor
	count    atomic.Int64
	fail     atomic.Bool
}

func (a *testAuditor) Record(ctx context.Context, q store.Querier, e auth.AuditEntry) error {
	a.count.Add(1)
	if a.fail.Load() && e.Action == "config_import.confirm" {
		return errors.New("injected audit failure")
	}
	return a.delegate.Record(ctx, q, e)
}

type testFixture struct {
	t      *testing.T
	h      http.Handler
	db     *store.DB
	audit  *testAuditor
	fs     *frps.Module
	log    *bytes.Buffer
	events *events.Subscription
}

func fixture(t *testing.T) *testFixture {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "import.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err = db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, n := range [][2]string{{"s", "frps"}, {"c", "frpc"}, {"v", "frpc"}} {
		if _, err = db.Exec(`INSERT INTO nodes (id,name,role,created_at,updated_at) VALUES (?,?,?,0,0)`, n[0], n[0], n[1]); err != nil {
			t.Fatal(err)
		}
	}
	box, err := secret.NewBox(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	output := &bytes.Buffer{}
	log := slog.New(slog.NewTextHandler(output, nil))
	bus := events.NewBus()
	a := &testAuditor{delegate: auth.New(auth.Deps{Log: log, DB: db, Secrets: box, Bus: bus})}
	n := node.New(node.Deps{Log: log, DB: db, Secrets: box, Bus: bus, Audit: a})
	i := instance.New(instance.Deps{Log: log, DB: db, Secrets: box, Bus: bus, Audit: a, Nodes: n, Gateway: n})
	fs := frps.New(frps.Deps{Log: log, DB: db, Secrets: box, Audit: a, Nodes: n, Instances: i})
	fc := frpc.New(frpc.Deps{Log: log, DB: db, Audit: a, Nodes: n, Instances: i, Servers: fs})
	tu := tunnel.New(tunnel.Deps{Log: log, DB: db, Secrets: box, Bus: bus, Audit: a, Servers: fs, Clients: fc, Instances: i, Gateway: n})
	fc.RegisterProxies(tu)
	m := New(db, fs, fc, tu, a)
	h, err := httpapi.New(httpapi.Options{Log: log, AdminAuth: testAuth{}, AgentAuth: testAuth{}, Ready: db.PingContext, Modules: []httpapi.Module{m, fs, fc}})
	if err != nil {
		t.Fatal(err)
	}
	sub := bus.Subscribe(32)
	t.Cleanup(sub.Close)
	return &testFixture{t, h, db, a, fs, output, sub}
}

type testAuth struct{}

func (testAuth) AuthenticateAdmin(r *http.Request) (httpapi.Principal, error) {
	if r.Header.Get("X-Test-Admin") == "yes" {
		return httpapi.Principal{}, nil
	}
	return httpapi.Principal{}, apierr.Unauthorized()
}
func (testAuth) AuthenticateAgent(*http.Request) (httpapi.Principal, error) {
	return httpapi.Principal{}, apierr.Unauthorized()
}
func (f *testFixture) post(action string, in request, admin bool) *httptest.ResponseRecorder {
	b, _ := json.Marshal(in)
	r := httptest.NewRequest("POST", "/api/v1/config-import/"+action, bytes.NewReader(b))
	r.Header.Set("Content-Type", "application/json")
	if admin {
		r.Header.Set("X-Test-Admin", "yes")
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	return w
}
func (f *testFixture) expect(action string, in request, status int) []byte {
	f.t.Helper()
	w := f.post(action, in, true)
	if w.Code != status {
		f.t.Fatalf("%s got %d expected %d: %s", action, w.Code, status, w.Body)
	}
	return w.Body.Bytes()
}
func (f *testFixture) count(table string) int {
	f.t.Helper()
	var n int
	if err := f.db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}
func (f *testFixture) unchanged(instances, tunnels, visitors, audits int) {
	f.t.Helper()
	for table, want := range map[string]int{"instances": instances, "tunnels": tunnels, "visitors": visitors, "audit_logs": audits, "config_revisions": 0, "node_commands": 0} {
		if n := f.count(table); n != want {
			f.t.Fatalf("%s has %d rows; expected %d", table, n, want)
		}
	}
}

func TestStoppedPreviewConfirmAndSecrets(t *testing.T) {
	f := fixture(t)
	const token = "unique-frps-token-value"
	req := request{Content: `{"bindPort":7000,"auth":{"token":"` + token + `"},"webServer":{"password":"unique-dashboard-password"}}`, NodeID: "s", PublicHost: "relay.test"}
	if f.post("preview", req, false).Code != 401 || f.post("confirm", req, false).Code != 401 {
		t.Fatal("not admin-only")
	}
	pv := f.expect("preview", req, 200)
	if !bytes.Contains(pv, []byte(`"can_confirm":true`)) || bytes.Contains(pv, []byte("unique-")) {
		t.Fatalf("redaction or preflight: %s", pv)
	}
	f.unchanged(0, 0, 0, 0)
	if f.audit.count.Load() != 0 {
		t.Fatal("preview called audit")
	}
	var created result
	_ = json.Unmarshal(f.expect("confirm", req, 201), &created)
	got, err := f.fs.AuthToken(t.Context(), f.db, created.InstanceID)
	if err != nil || got != token {
		t.Fatal("original frps token was not preserved")
	}
	cfg := `{"serverAddr":"relay.test","user":"old-user","auth":{"token":"unique-obsolete-token"},"proxies":[{"name":"private","type":"stcp","localPort":22,"secretKey":"unique-private-key"}],"visitors":[{"name":"user-side","type":"stcp","serverName":"private","bindPort":8010,"secretKey":"unique-old-visitor-key"}]}`
	x, y := 0, 1
	picks := []selection{{Index: &x}, {Index: &y}}
	client := request{Content: cfg, NodeID: "c", Tunnels: &picks}
	pv = f.expect("preview", client, 200)
	for _, s := range []string{`"can_confirm":true`, "token_changed", "visitor_key_changed", "proxy_prefix_changed", created.InstanceID} {
		if !bytes.Contains(pv, []byte(s)) {
			t.Fatalf("missing %s: %s", s, pv)
		}
	}
	if bytes.Contains(pv, []byte("unique-")) {
		t.Fatal("secret leak in preview")
	}
	f.unchanged(1, 0, 0, 2)
	select {
	case <-f.events.C:
		t.Fatal("preview published an event")
	default:
	}
	out := f.expect("confirm", client, 201)
	if bytes.Contains(out, []byte("unique-")) || !bytes.Contains(out, []byte(`"desired_state":"stopped"`)) {
		t.Fatalf("wrong confirm output: %s", out)
	}
	f.unchanged(2, 1, 1, 6)
	var running, enabled int
	_ = f.db.QueryRow(`SELECT count(*) FROM instances WHERE desired_state <> 'stopped'`).Scan(&running)
	_ = f.db.QueryRow(`SELECT count(*) FROM tunnels WHERE enabled = 1`).Scan(&enabled)
	if running != 0 || enabled != 1 {
		t.Fatal("instance/tunnel initial state not preserved")
	}
	rows, err := f.db.Query(`SELECT detail FROM audit_logs`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(data, "unique-") {
			t.Fatal("secret entered audit")
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(f.log.String(), "unique-") {
		t.Fatal("secret entered log")
	}
}

func TestConflictsAndAtomicRollback(t *testing.T) {
	f := fixture(t)
	s := request{Content: `{"bindPort":7000}`, NodeID: "s", PublicHost: "relay.test"}
	f.expect("confirm", s, 201)
	conflict := f.expect("preview", s, 200)
	if !bytes.Contains(conflict, []byte("port_conflict")) {
		t.Fatalf("missing conflict: %s", conflict)
	}
	f.expect("confirm", s, 409)
	x, y := 0, 1
	picks := []selection{{Index: &x}, {Index: &y}}
	c := request{Content: `{"serverAddr":"relay.test","proxies":[{"name":"one","type":"tcp","localPort":22,"remotePort":8111},{"name":"two","type":"tcp","localPort":22,"remotePort":8111}]}`, NodeID: "c", Tunnels: &picks}
	issue := f.expect("confirm", c, 409)
	if !bytes.Contains(issue, []byte(`"index":1`)) {
		t.Fatalf("missing indexed conflict: %s", issue)
	}
	f.unchanged(1, 0, 0, 2)
	changed := 8112
	picks[1].RemotePort = &changed
	f.audit.fail.Store(true)
	f.expect("confirm", c, 500)
	if logs := f.log.String(); !strings.Contains(logs, "error_type=") || strings.Contains(logs, "injected audit failure") {
		t.Fatal("500 logging did not preserve only the safe cause type")
	}
	f.unchanged(1, 0, 0, 2)
	select {
	case <-f.events.C:
		t.Fatal("failed transaction published an event")
	default:
	}
	f.audit.fail.Store(false)
	f.expect("confirm", c, 201)
	f.unchanged(2, 2, 0, 6)
}

func TestConcurrentConfirm(t *testing.T) {
	f := fixture(t)
	req := request{Content: `{"bindPort":7000}`, NodeID: "s", PublicHost: "relay.test"}
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make(chan int, 2)
	for range 2 {
		wg.Go(func() { <-start; w := f.post("confirm", req, true); results <- w.Code })
	}
	close(start)
	wg.Wait()
	close(results)
	counts := map[int]int{}
	for s := range results {
		counts[s]++
	}
	if counts[201] != 1 || counts[409] != 1 {
		t.Fatalf("expected a commit and a conflict; got %v", counts)
	}
	f.unchanged(1, 0, 0, 2)
}

func TestVisitorTargetAndOriginalEnableState(t *testing.T) {
	f := fixture(t)
	f.expect("confirm", request{Content: "[common]\nbind_port=7000", NodeID: "s", PublicHost: "relay.test"}, 201)
	zero := 0
	picks := []selection{{Index: &zero}}
	v := request{Content: `{"serverAddr":"relay.test","visitors":[{"name":"local","type":"stcp","serverName":"private","bindPort":8001}]}`, NodeID: "v", Tunnels: &picks}
	diagnostic := f.expect("preview", v, 200)
	if !bytes.Contains(diagnostic, []byte(`"importable":false`)) || !bytes.Contains(diagnostic, []byte("target_unavailable")) {
		t.Fatalf("missing target diagnostic: %s", diagnostic)
	}
	f.expect("confirm", v, 422)
	f.unchanged(1, 0, 0, 2)
	f.expect("confirm", request{Content: "serverAddr: relay.test\nproxies:\n  - name: private\n    type: stcp\n    enabled: false\n    localPort: 22\n    secretKey: test-secret", NodeID: "c", Tunnels: &picks}, 201)
	f.expect("confirm", v, 201)
	var enabled bool
	if err := f.db.QueryRow(`SELECT enabled FROM tunnels`).Scan(&enabled); err != nil || enabled {
		t.Fatal("disabled proxy did not remain disabled", err)
	}
	f.unchanged(3, 1, 1, 8)
}
