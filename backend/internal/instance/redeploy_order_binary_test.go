package instance_test

import (
	"bytes"
	"fmt"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin/frptest"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

func TestE2ERedeployReconnectOrdering(t *testing.T) {
	bin := os.Getenv("ZFRP_E2E_BINARY")
	if bin == "" {
		t.Skip("设置 ZFRP_E2E_BINARY 运行进程级联调")
	}
	asset, archive := readApplyFixture(t)
	for _, mode := range []string{"restart_existing", "start_first_apply", "lost_apply_result"} {
		t.Run(mode, func(t *testing.T) {
			jar, _ := cookiejar.New(nil)
			b := &binarySite{t: t, bin: bin, panelDir: t.TempDir(), serverDir: t.TempDir(),
				addr: fmt.Sprintf("127.0.0.1:%d", frptest.Port(t)), http: &http.Client{Jar: jar, Timeout: 3 * time.Second}, setup: "redeploy-order-test-token"}
			panel := b.panel()
			defer panel.stop(syscall.SIGTERM)
			b.call("POST", "/auth/setup", obj{"setup_token": b.setup, "username": "order-test", "password": "redeploy-order-test-password"}, 201)
			oldStarted, allowOld := make(chan struct{}), make(chan struct{})
			var started, released sync.Once
			mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/slow/") {
					started.Do(func() { close(oldStarted) })
					select {
					case <-r.Context().Done():
						return
					case <-allowOld:
					}
				}
				http.ServeContent(w, r, asset.FileName, time.Time{}, bytes.NewReader(archive))
			}))
			defer mirror.Close()
			defer released.Do(func() { close(allowOld) })
			setMirror := func(name string) {
				b.call("PATCH", "/settings", obj{"frp_download_mirror": mirror.URL + "/" + name}, 200)
			}
			setMirror("initial")
			if mode == "start_first_apply" {
				setMirror("slow")
			}

			commands, results := make(chan protocol.Envelope, 64), make(chan protocol.Envelope, 64)
			relay := newObservedBinaryRelay(t, "http://"+b.addr, func(fromAgent bool, e protocol.Envelope) {
				if fromAgent && e.Type == protocol.TypeResult {
					results <- e
				} else if !fromAgent && (e.Type == protocol.TypeInstanceApply || e.Type == protocol.TypeInstanceControl) {
					commands <- e
				}
			})
			nextCommand := func(typ protocol.Type) protocol.Envelope {
				t.Helper()
				select {
				case got := <-commands:
					if got.Type != typ {
						t.Fatalf("wire command order: got %s, want %s", got.Type, typ)
					}
					return got
				case <-time.After(20 * time.Second):
					t.Fatalf("did not receive %s", typ)
					return protocol.Envelope{}
				}
			}
			side := b.agent(b.serverDir, relay.URL, b.code(obj{"node_name": "order-agent", "role": "frps"}))
			defer side.stop(syscall.SIGTERM)
			nid := b.online(b.serverDir)
			var held <-chan protocol.Envelope
			if mode == "lost_apply_result" {
				held = relay.holdResult()
			}
			port := frptest.Port(t)
			iid := b.call("POST", "/frps", obj{"node_id": nid, "name": "order-frps", "public_host": "127.0.0.1", "bind_addr": "127.0.0.1", "bind_port": port}, 201)["id"].(string)
			path := "/instances/" + iid
			old := nextCommand(protocol.TypeInstanceApply)
			var installed, hidden string
			if mode == "restart_existing" {
				b.synced(iid)
				// Hide the cached package to make downloading observable for the next
				// configuration; the current Linux frps process is still running.
				installed = filepath.Join(b.serverDir, "versions", asset.Version+"-"+asset.SHA256)
				hidden = filepath.Join(b.serverDir, "saved-frp-fixture")
				if err := os.Rename(installed, hidden); err != nil {
					t.Fatal(err)
				}
				setMirror("slow")
				port = frptest.Port(t)
				b.call("PATCH", "/frps/"+iid, obj{"bind_port": port}, 200)
				old = nextCommand(protocol.TypeInstanceApply)
			}
			apply, err := protocol.Decode[protocol.InstanceApply](old)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "lost_apply_result" {
				select {
				case result := <-held:
					if result.ReplyTo != old.ID || result.Error != nil || b.commandStatus(old.ID) != "sent" {
						t.Fatalf("apply must succeed locally with result withheld: %+v", result.Error)
					}
				case <-time.After(20 * time.Second):
					t.Fatal("no successful apply result intercepted")
				}
				b.call("POST", path+"/redeploy", obj{}, 202)
				relay.block(true)
				b.waitOnline(nid, false)
				relay.releaseResult()
				relay.block(false)
			} else {
				select {
				case <-oldStarted:
				case <-time.After(20 * time.Second):
					t.Fatal("old apply never started downloading")
				}
				action := "restart"
				if mode == "start_first_apply" {
					// Restart is deliberately unavailable before any revision applied.
					b.call("POST", path+"/control", obj{"action": "restart"}, 409)
					action = "start"
				}
				b.call("POST", path+"/control", obj{"action": action}, 202)
				control := nextCommand(protocol.TypeInstanceControl)
				setMirror("new")
				b.call("POST", path+"/redeploy", obj{}, 202)
				side.stop(syscall.SIGKILL)
				if installed != "" {
					if err := os.Rename(hidden, installed); err != nil {
						t.Fatal(err)
					}
				}
				side = b.agent(b.serverDir, relay.URL, "")
				defer side.stop(syscall.SIGTERM)
				if got := nextCommand(protocol.TypeInstanceApply); got.ID != old.ID {
					t.Fatal("queued control lost its preceding apply on reconnect")
				}
				if got := nextCommand(protocol.TypeInstanceControl); got.ID != control.ID {
					t.Fatal("original control was not replayed after the original apply")
				}
				released.Do(func() { close(allowOld) })
				deadline := time.After(20 * time.Second)
				for {
					select {
					case e := <-results:
						if e.ReplyTo != control.ID {
							continue
						}
						report, err := protocol.Decode[protocol.InstanceReport](e)
						if e.Error != nil || err != nil || report.AppliedRevision != apply.Revision {
							t.Fatalf("control %s acted on revision %d, want %d: %v / %v", action, report.AppliedRevision, apply.Revision, e.Error, err)
						}
					case <-deadline:
						t.Fatal("control did not finish")
					}
					break
				}
			}
			fresh := nextCommand(protocol.TypeInstanceApply)
			payload, err := protocol.Decode[protocol.InstanceApply](fresh)
			if err != nil || fresh.ID == old.ID || payload.Revision != apply.Revision+1 {
				t.Fatalf("replacement revision = %d, want %d, err=%v", payload.Revision, apply.Revision+1, err)
			}
			b.synced(iid)
			s := b.call("GET", path, nil, 200)["sync"].(obj)
			if s["applied_revision"] != float64(payload.Revision) || s["latest_revision"] != float64(payload.Revision) {
				t.Fatalf("unexpected final sync: %+v", s)
			}
			want := "succeeded"
			if mode == "lost_apply_result" {
				want = "expired"
			}
			if got := b.commandStatus(old.ID); got != want {
				t.Fatalf("old apply status = %s, want %s", got, want)
			}
			conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			_ = conn.Close()
		})
	}
}
