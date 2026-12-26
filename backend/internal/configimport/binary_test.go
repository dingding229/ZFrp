package configimport

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin"
	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin/frptest"
)

func TestE2EConfigImportManualStart(t *testing.T) {
	bin := os.Getenv("ZFRP_E2E_BINARY")
	if bin == "" {
		t.Skip("设置 ZFRP_E2E_BINARY 运行真实导入与流量联调")
	}
	panelDir, sdir, cdir := t.TempDir(), t.TempDir(), t.TempDir()
	asset := frptest.Asset(t)
	for _, dir := range []string{sdir, cdir} {
		versions, err := frpbin.New(filepath.Join(dir, "versions"), nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := versions.Ensure(t.Context(), asset, nil); err != nil {
			t.Fatal(err)
		}
	}
	addr := fmt.Sprintf("127.0.0.1:%d", frptest.Port(t))
	base := "http://" + addr
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Timeout: 3 * time.Second}
	setup := rand.Text()
	spawnImportBinary(t, bin, "server", "ZFRP_LISTEN="+addr, "ZFRP_DATA_DIR="+panelDir, "ZFRP_SETUP_TOKEN="+setup, "ZFRP_PUBLIC_URL="+base)
	frptest.Eventually(t, "面板已就绪", func() bool {
		r, e := client.Get(base + "/readyz")
		if e != nil {
			return false
		}
		r.Body.Close()
		return r.StatusCode == 200
	})
	call := func(method, path string, payload any, want int) object {
		t.Helper()
		var body io.Reader
		if payload != nil {
			b, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			body = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(t.Context(), method, base+"/api/v1"+path, body)
		if err != nil {
			t.Fatal(err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		r, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var out object
		if r.StatusCode != want {
			b, _ := io.ReadAll(r.Body)
			t.Fatalf("%s %s got %d not %d: %s", method, path, r.StatusCode, want, b)
		}
		if err := json.NewDecoder(r.Body).Decode(&out); err != nil && err != io.EOF {
			t.Fatal(err)
		}
		return out
	}
	call("POST", "/auth/setup", object{"setup_token": setup, "username": "import-e2e", "password": rand.Text()}, 201)
	enroll := func(dir, role string) string {
		t.Helper()
		code := call("POST", "/enrollments", object{"node_name": "import-" + role, "role": role}, 201)["code"].(string)
		spawnImportBinary(t, bin, "agent", "ZFRP_AGENT_DIR="+dir, "ZFRP_PANEL_URL="+base, "ZFRP_ALLOW_INSECURE=true", "ZFRP_ENROLL_CODE="+code)
		var id string
		frptest.Eventually(t, "agent online", func() bool {
			var identity struct {
				ID string `json:"node_id"`
			}
			raw, _ := os.ReadFile(filepath.Join(dir, "identity.json"))
			_ = json.Unmarshal(raw, &identity)
			id = identity.ID
			if id == "" {
				return false
			}
			return call("GET", "/nodes/"+id, nil, 200)["online"] == true
		})
		return id
	}
	serverNode, clientNode := enroll(sdir, "frps"), enroll(cdir, "frpc")
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { backend.Close() })
	go func() {
		for {
			c, err := backend.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _ = c.SetDeadline(time.Now().Add(2 * time.Second)); _, _ = io.CopyN(c, c, 4) }()
		}
	}()
	bind, remote := frptest.Port(t), frptest.Port(t)
	for remote == bind {
		remote = frptest.Port(t)
	}
	token := rand.Text()
	s := request{Content: fmt.Sprintf("bindAddr = \"127.0.0.1\"\nbindPort = %d\nauth.token = %q\n", bind, token), NodeID: serverNode, PublicHost: "127.0.0.1"}
	if p := call("POST", "/config-import/preview", s, 200); p["can_confirm"] != true {
		t.Fatalf("server preflight: %v", p["issues"])
	}
	serverID := call("POST", "/config-import/confirm", s, 201)["instance_id"].(string)
	zero := 0
	picks := []selection{{Index: &zero}}
	c := request{Content: fmt.Sprintf(`{"serverAddr":"127.0.0.1","serverPort":%d,"auth":{"token":%q},"proxies":[{"name":"echo","type":"tcp","localIP":"127.0.0.1","localPort":%d,"remotePort":%d}]}`, bind, token, backend.Addr().(*net.TCPAddr).Port, remote), NodeID: clientNode, Tunnels: &picks}
	p := call("POST", "/config-import/preview", c, 200)
	if p["suggested_frps_id"] != serverID || p["can_confirm"] != true {
		t.Fatalf("client preflight: %v", p["issues"])
	}
	clientID := call("POST", "/config-import/confirm", c, 201)["instance_id"].(string)
	for _, id := range []string{serverID, clientID} {
		obj := call("GET", "/instances/"+id, nil, 200)
		if obj["desired_state"] != "stopped" {
			t.Fatalf("unexpected initial desired state: %v", obj["desired_state"])
		}
	}
	remoteAddr := fmt.Sprintf("127.0.0.1:%d", remote)
	for _, port := range []int{bind, remote} {
		if conn, e := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 300*time.Millisecond); e == nil {
			conn.Close()
			t.Fatal("import started a listener before manual control")
		}
	}
	for _, id := range []string{serverID, clientID} {
		call("POST", "/instances/"+id+"/control", object{"action": "start"}, 202)
		frptest.Eventually(t, "instance running", func() bool { return call("GET", "/instances/"+id, nil, 200)["state"] == "running" })
	}
	frptest.Eventually(t, "imported TCP tunnel forwards real traffic", func() bool {
		conn, err := net.DialTimeout("tcp", remoteAddr, 300*time.Millisecond)
		if err != nil {
			return false
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		if _, err = io.WriteString(conn, "echo"); err != nil {
			return false
		}
		b := make([]byte, 4)
		_, err = io.ReadFull(conn, b)
		return err == nil && string(b) == "echo"
	})
}

func spawnImportBinary(t *testing.T, bin, mode string, env ...string) {
	t.Helper()
	f, e := os.CreateTemp(t.TempDir(), mode+".log")
	if e != nil {
		t.Fatal(e)
	}
	cmd := exec.Command(bin, mode)
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "ZFRP_") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(cmd.Env, env...)
	cmd.Stdout = f
	cmd.Stderr = f
	if e := cmd.Start(); e != nil {
		f.Close()
		t.Fatal(e)
	}
	f.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(12 * time.Second):
			_ = cmd.Process.Kill()
			<-done
			t.Error("test subprocess failed to stop")
		}
		if t.Failed() {
			if b, e := os.ReadFile(f.Name()); e == nil {
				t.Logf("%s: %s", mode, b)
			}
		}
	})
}
