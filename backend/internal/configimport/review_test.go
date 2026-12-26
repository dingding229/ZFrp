package configimport

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCreateWithBusyConnectionPool(t *testing.T) {
	for _, mode := range []string{"frps", "frpc", "import-confirm", "import-preview", "frps-background"} {
		for _, count := range []int{12, 24} {
			t.Run(fmt.Sprintf("%s/%d", mode, count), func(t *testing.T) {
				f := fixture(t)
				var server result
				if mode == "frpc" {
					if err := json.Unmarshal(f.expect("confirm", request{Content: "bindPort=7000", NodeID: "s", PublicHost: "relay.test"}, 201), &server); err != nil {
						t.Fatal(err)
					}
				}
				role := "frps"
				if mode == "frpc" {
					role = "frpc"
				}
				for i := range count {
					id := fmt.Sprintf("node-%d", i)
					if _, err := f.db.Exec("INSERT INTO nodes (id,name,role,created_at,updated_at) VALUES (?,?,?,0,0)", id, id, role); err != nil {
						t.Fatal(err)
					}
				}
				// Take the write lock first and let the requests occupy the other seven
				// pool connections before admitting the first creation transaction.
				hold, err := f.db.BeginTx(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer hold.Rollback()
				start := make(chan struct{})
				failures := make(chan error, count)
				elapsed := make(chan time.Duration, count)
				var wg sync.WaitGroup
				for i := range count {
					wg.Go(func() {
						<-start
						begun := time.Now()
						defer func() { elapsed <- time.Since(begun) }()
						id := fmt.Sprintf("node-%d", i)
						if mode == "frps-background" && i != 0 {
							if err := f.db.Tx(t.Context(), func(q *sql.Tx) error {
								_, err := q.ExecContext(t.Context(), "UPDATE nodes SET updated_at=1 WHERE id=?", id)
								return err
							}); err != nil {
								failures <- err
							}
							return
						}
						path, want := "/frps", 201
						var payload any = object{"node_id": id, "name": "direct-frps", "public_host": "relay.test", "bind_port": 7000}
						switch mode {
						case "frpc":
							path = "/frpc"
							payload = object{"node_id": id, "frps_id": server.InstanceID}
						case "import-confirm", "import-preview":
							path = "/config-import/confirm"
							if mode == "import-preview" {
								path = "/config-import/preview"
								want = 200
							}
							payload = request{Content: "bindPort=7000", NodeID: id, PublicHost: "relay.test"}
						}
						raw, _ := json.Marshal(payload)
						r := httptest.NewRequest("POST", "/api/v1"+path, bytes.NewReader(raw))
						r.Header.Set("X-Test-Admin", "yes")
						r.Header.Set("Content-Type", "application/json")
						w := httptest.NewRecorder()
						f.h.ServeHTTP(w, r)
						if w.Code != want || (mode == "import-preview" && !bytes.Contains(w.Body.Bytes(), []byte("\"can_confirm\":true"))) {
							failures <- fmt.Errorf("%s status=%d body=%s", id, w.Code, w.Body)
						}
					})
				}
				close(start)
				deadline := time.Now().Add(time.Second)
				for f.db.Stats().InUse < 8 && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
				saturated := f.db.Stats().InUse >= 8
				err = hold.Commit()
				wg.Wait()
				close(failures)
				close(elapsed)
				if err != nil || !saturated {
					t.Fatalf("did not fill the pool: saturated=%t err=%v", saturated, err)
				}
				for err := range failures {
					t.Error(err)
				}
				var slowest time.Duration
				for d := range elapsed {
					slowest = max(slowest, d)
				}
				t.Logf("%s %d: max request latency %s", mode, count, slowest)
			})
		}
	}
}

func TestTOMLPreflightBudget(t *testing.T) {
	f := fixture(t)
	for _, test := range []struct {
		name   string
		n      int
		format string
	}{
		{"flat", 120000, "k%s=1\n"}, {"tables", 60000, "[k%d]\n"}, {"dotted", 30000, "a.k%d.b=1\n"}, {"inline", 10000, "k%d=1,"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var b strings.Builder
			if test.name == "inline" {
				b.WriteString("x={")
			}
			for i := range test.n {
				if test.name == "flat" {
					fmt.Fprintf(&b, test.format, strconv.FormatInt(int64(i), 36))
				} else {
					fmt.Fprintf(&b, test.format, i)
				}
			}
			if test.name == "inline" {
				b.WriteString("last=1}")
			}
			if b.Len() > maxContent {
				t.Fatalf("fixture exceeds body limit: %d", b.Len())
			}
			in := request{Content: b.String(), Format: "toml", Kind: "frps", NodeID: "s", PublicHost: "relay.test"}
			begun := time.Now()
			for _, action := range []string{"preview", "confirm"} {
				raw := f.expect(action, in, 422)
				if !bytes.Contains(raw, []byte("toml_structure_limit")) {
					t.Fatalf("expected TOML structure error: %s", raw)
				}
			}
			d := time.Since(begun)
			t.Logf("%d declarations, %d bytes: preview+confirm %s", test.n, b.Len(), d)
			if d > time.Second {
				t.Fatalf("over-budget TOML was slow: %s", d)
			}
		})
	}
	// Delimiters in comments, quoted keys/values and multiline strings do not
	// consume the budget; neither do the brackets of arrays inside values.
	noise := strings.Repeat("[a] == # ", maxTOMLStatements)
	doc := fmt.Sprintf("bindPort=7000\n# %s\n\"x=%s\"=1\nnote='''\n%s\n'''\nmsg=\"\"\"start \\\"\n%s\nend\"\"\"\narray=[\n { a=1, b=2 },\n]\n", noise, "quoted-key="+strings.Repeat("=", maxTOMLStatements), noise, noise)
	if p := interpret(request{Content: doc, Format: "toml"}); p.blocked() || p.Kind != "frps" {
		t.Fatalf("opaque TOML syntax exhausted the budget: %+v", p.Issues)
	}
	var valid strings.Builder
	valid.WriteString("serverAddr=\"relay.test\"\n")
	for i := range maxEntries {
		// Twenty fields per proxy, including nested transport, health and headers.
		fmt.Fprintf(&valid, `[[proxies]]
name="p%d"
type="http"
localIP="127.0.0.1"
localPort=8080
enabled=true
customDomains=["proxy%d.test"]
locations=["/"]
hostHeaderRewrite="service.test"
transport.useEncryption=true
transport.useCompression=true
transport.bandwidthLimit="1MB"
transport.bandwidthLimitMode="client"
healthCheck.type="http"
healthCheck.timeoutSeconds=3
healthCheck.maxFailed=3
healthCheck.intervalSeconds=10
healthCheck.path="/health"
httpUser="example"
requestHeaders.set.X-Test="example"
responseHeaders.set.X-Test="example"
`, i, i)
	}
	if p := interpret(request{Content: valid.String()}); p.blocked() || len(p.Tunnels) != maxEntries {
		t.Fatalf("256 proxies with twenty fields must fit: count=%d issues=%+v", len(p.Tunnels), p.Issues)
	} else {
		for _, e := range p.Tunnels {
			if !e.Importable {
				t.Fatalf("proxy %d is not importable: %+v", e.Index, p.Issues)
			}
		}
	}
}

func TestParseAdmissionCancellation(t *testing.T) {
	m := New(nil, nil, nil, nil, nil)
	for range cap(m.parseSlots) {
		m.parseSlots <- struct{}{}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := m.parseRequest(ctx, request{Content: "bindPort=7000"}); done <- err }()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("wrong cancellation: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("admission did not honor cancel")
	}
	if len(m.parseSlots) != cap(m.parseSlots) {
		t.Fatal("canceled request took or released another request's slot")
	}
}

func TestOfficialFRPConfigurations(t *testing.T) {
	for _, test := range []struct{ file, kind, format string }{
		{"frps_full_example.toml", "frps", "toml"}, {"frpc_full_example.toml", "frpc", "toml"},
		{"frps_legacy_full.ini", "frps", "ini"}, {"frpc_legacy_full.ini", "frpc", "ini"},
	} {
		t.Run(test.file, func(t *testing.T) {
			b, err := os.ReadFile("testdata/" + test.file)
			if err != nil {
				t.Fatal(err)
			}
			for _, kind := range []string{"auto", test.kind} {
				p := interpret(request{Content: string(b), Kind: kind})
				if p.Kind != test.kind || p.Format != test.format || p.blocked() {
					t.Fatalf("kind=%q detected=%s/%s issues=%+v", kind, p.Kind, p.Format, p.Issues)
				}
				if kind == "frps" && test.format == "ini" {
					if len(p.Tunnels) != 0 || p.Instance.Fields["bind_port"] != 7000 || !hasIssue(p, "http_plugins_unsupported") {
						t.Fatal("legacy HTTP plugins affected the server import")
					}
				}
				if kind == "frpc" && len(p.Tunnels) < 10 {
					t.Fatal("expected the complete client example")
				}
			}
			if test.kind == "frps" {
				f := fixture(t)
				f.expect("confirm", request{Content: string(b), NodeID: "s", PublicHost: "relay.test"}, 201)
			}
		})
	}
}

func hasIssue(p *preview, code string) bool {
	for _, i := range p.Issues {
		if i.Code == code {
			return true
		}
	}
	return false
}

func TestFRPFieldSemantics(t *testing.T) {
	for _, doc := range []string{
		"BindPORT=7000\nvhostHttpPort=8080", "BindPORT: 7000\nvhostHttpPort: 8080\nkcpBindPort: null", "{\"BINDPORT\":7000,\"VhostHttpPort\":8080,\"KCPBindPort\":null}",
	} {
		p := interpret(request{Content: doc})
		if p.blocked() || p.Kind != "frps" || p.Instance.Fields["vhost_http_port"] != 8080 || p.Instance.Fields["kcp_bind_port"] != nil {
			t.Fatalf("case/null handling: %+v", p)
		}
	}
	for _, doc := range []string{
		"bindPort=1\nBINDPORT=2", "bindPort: null\nBINDPORT: 2", "{\"bindPort\":null,\"BINDPORT\":2}", "{\"serverAddr\":\"relay.test\",\"proxies\":[{\"NAME\":\"x\",\"name\":\"y\"}]}",
	} {
		p := interpret(request{Content: doc})
		if !p.blocked() || !hasIssue(p, "duplicate_field") {
			t.Fatalf("case duplicate accepted: %+v", p)
		}
	}
	p := interpret(request{Content: "serverAddr: relay.test\nproxies:\n  - name: private\n    type: stcp\n    localPort: 22\n    allowusers: [existing-user]\n  - name: rotate\n    type: sudp\n    localPort: 53\n    SECRETKEY: null\nvisitors:\n  - name: visitor\n    type: stcp\n    serverName: private\n    Plugin: {type: example}\n"})
	if len(p.Tunnels) != 3 || p.Tunnels[0].Importable || !p.Tunnels[1].Importable || p.Tunnels[2].Importable || !hasIssue(p, "allow_users_unsupported") || !hasIssue(p, "plugin_unsupported") || !hasIssue(p, "private_key_generated") {
		t.Fatalf("unsafe field change: %+v", p.Issues)
	}
	for _, x := range []struct {
		s        string
		want, ok bool
	}{{"yes", true, true}, {"ON", true, true}, {"n", false, true}, {"Off", false, true}, {"oN", false, false}, {"Y", false, false}} {
		v, ok := legacyBool(x.s)
		if v != x.want || ok != x.ok {
			t.Fatalf("bool %q: %v %v", x.s, v, ok)
		}
	}
}
