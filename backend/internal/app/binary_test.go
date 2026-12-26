package app

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin"
	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin/frptest"
	"github.com/dingding229/ZFrp/backend/internal/config"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

type obj = map[string]any

type binarySite struct {
	t                               *testing.T
	bin, dir, addr, setup, password string
	client                          *http.Client
}

type child struct {
	cmd  *exec.Cmd
	done chan error
	once sync.Once
}

func binaryW3(t *testing.T) *binarySite {
	t.Helper()
	bin := os.Getenv("ZFRP_E2E_BINARY")
	if bin == "" {
		t.Skip("设置 ZFRP_E2E_BINARY 运行正式程序联调")
	}
	jar, err := cookiejar.New(nil)
	mustW3(t, err)
	return &binarySite{t: t, bin: bin, dir: t.TempDir(), addr: fmt.Sprintf("127.0.0.1:%d", frptest.Port(t)),
		setup: rand.Text(), password: rand.Text(), client: &http.Client{Jar: jar, Timeout: 4 * time.Second}}
}

func (s *binarySite) command(ctx context.Context, args []string, env ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, s.bin, args...)
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "ZFRP_") {
			c.Env = append(c.Env, v)
		}
	}
	c.Env = append(c.Env, "ZFRP_DATA_DIR="+s.dir, "ZFRP_LISTEN="+s.addr, "ZFRP_PUBLIC_URL="+s.base(), "ZFRP_SETUP_TOKEN="+s.setup)
	c.Env = append(c.Env, env...)
	return c
}

func (s *binarySite) spawn(name string, options ...string) *child {
	s.t.Helper()
	f, err := os.CreateTemp(s.t.TempDir(), name)
	mustW3(s.t, err)
	c := s.command(context.Background(), []string{name}, options...)
	c.Stdout, c.Stderr = f, f
	mustW3(s.t, c.Start())
	mustW3(s.t, f.Close())
	p := &child{cmd: c, done: make(chan error, 1)}
	go func() { p.done <- c.Wait() }()
	s.t.Cleanup(func() {
		p.stop(s.t)
		if s.t.Failed() {
			if buf, err := os.ReadFile(f.Name()); err == nil {
				s.t.Logf("%s: %s", name, buf)
			}
		}
	})
	return p
}

func (p *child) stop(t *testing.T) {
	p.once.Do(func() {
		_ = p.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case err := <-p.done:
			if err != nil {
				t.Errorf("子进程异常退出: %v", err)
			}
		case <-time.After(25 * time.Second):
			_ = p.cmd.Process.Kill()
			<-p.done
			t.Error("子进程未按时停止")
		}
	})
}

func (s *binarySite) base() string { return "http://" + s.addr }

func (s *binarySite) panel() *child {
	p := s.spawn("server")
	frptest.Eventually(s.t, "面板启动", func() bool {
		status, _ := s.request("GET", "/readyz", "", nil)
		return status == 200
	})
	return p
}

func (s *binarySite) request(method, path, contentType string, b io.Reader) (int, []byte) {
	req, err := http.NewRequestWithContext(s.t.Context(), method, s.base()+path, b)
	mustW3(s.t, err)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := s.client.Do(req)
	if err != nil {
		return 0, nil
	}
	defer res.Body.Close()
	out, err := io.ReadAll(res.Body)
	if err != nil {
		return 0, nil
	}
	return res.StatusCode, out
}

func (s *binarySite) api(method, path string, b obj) (int, []byte) {
	var data io.Reader
	if b != nil {
		raw, err := json.Marshal(b)
		mustW3(s.t, err)
		data = bytes.NewReader(raw)
	}
	return s.request(method, "/api/v1"+path, "application/json", data)
}

func (s *binarySite) call(method, path string, b obj, want int) obj {
	s.t.Helper()
	status, raw := s.api(method, path, b)
	if status != want {
		s.t.Fatalf("%s %s: HTTP %d，应为 %d: %s", method, path, status, want, raw)
	}
	if len(raw) == 0 {
		return nil
	}
	var v obj
	mustW3(s.t, json.Unmarshal(raw, &v))
	return v
}

func (s *binarySite) setupAccount() {
	s.call("POST", "/auth/setup", obj{"setup_token": s.setup, "username": "w3-test", "password": s.password}, 201)
}

func (s *binarySite) login() {
	s.call("POST", "/auth/login", obj{"username": "w3-test", "password": s.password}, 200)
}

func (s *binarySite) launchAgent(dir, code string) *child {
	return s.spawn("agent", "ZFRP_AGENT_DIR="+dir, "ZFRP_PANEL_URL="+s.base(), "ZFRP_ALLOW_INSECURE=true", "ZFRP_ENROLL_CODE="+code)
}

func (s *binarySite) enroll(v obj) string {
	return s.call("POST", "/enrollments", v, 201)["code"].(string)
}

type identityW3 struct {
	NodeID string `json:"node_id"`
	Secret string `json:"secret"`
}

func readIdentity(dir string) (v identityW3) {
	raw, _ := os.ReadFile(filepath.Join(dir, "identity.json"))
	_ = json.Unmarshal(raw, &v)
	return v
}

func (s *binarySite) online(id string, want bool) {
	frptest.Eventually(s.t, "节点在线状态变化", func() bool {
		status, raw := s.api("GET", "/nodes/"+id, nil)
		var v obj
		return status == 200 && json.Unmarshal(raw, &v) == nil && v["online"] == want
	})
}

func (s *binarySite) synced(id string, after float64) float64 {
	var rev float64
	frptest.Eventually(s.t, "实例运行且修订已应用", func() bool {
		status, raw := s.api("GET", "/instances/"+id, nil)
		var v struct {
			State string
			Sync  struct {
				Status   string
				Revision float64 `json:"applied_revision"`
			}
		}
		if status != 200 || json.Unmarshal(raw, &v) != nil {
			return false
		}
		rev = v.Sync.Revision
		return v.State == "running" && v.Sync.Status == "synced" && rev > after
	})
	return rev
}

type runningSite struct {
	server, device                             *child
	frpsDir, frpcDir, frpsID, frpcID, tunnelID string
	side, client                               identityW3
	trafficURL                                 string
}

func (s *binarySite) provision(token string, imported bool) runningSite {
	t := s.t
	v := runningSite{frpsDir: t.TempDir(), frpcDir: t.TempDir()}
	a := frptest.Asset(t)
	for _, dir := range []string{v.frpsDir, v.frpcDir} {
		versions, err := frpbin.New(filepath.Join(dir, "versions"), nil)
		mustW3(t, err)
		if err := versions.Ensure(t.Context(), a, nil); err != nil {
			t.Fatal(err)
		}
	}
	v.server = s.launchAgent(v.frpsDir, s.enroll(obj{"node_name": "w3-frps", "role": "frps"}))
	v.device = s.launchAgent(v.frpcDir, s.enroll(obj{"node_name": "w3-frpc", "role": "frpc"}))
	frptest.Eventually(t, "两台设备写入注册凭证", func() bool {
		v.side, v.client = readIdentity(v.frpsDir), readIdentity(v.frpcDir)
		return v.side.NodeID != "" && v.client.NodeID != ""
	})
	s.online(v.side.NodeID, true)
	s.online(v.client.NodeID, true)
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "w3-real-tunnel") }))
	t.Cleanup(echo.Close)
	var port int
	_, err := fmt.Sscanf(echo.Listener.Addr().String(), "127.0.0.1:%d", &port)
	mustW3(t, err)
	remote := frptest.Port(t)
	if imported {
		bind := frptest.Port(t)
		server := fmt.Sprintf(`{"bindAddr":"127.0.0.1","proxyBindAddr":"127.0.0.1","bindPort":%d,"auth":{"token":%q}}`, bind, token)
		v.frpsID = s.call("POST", "/config-import/confirm", obj{"node_id": v.side.NodeID, "name": "w3-frps", "public_host": "127.0.0.1", "content": server}, 201)["instance_id"].(string)
		client := fmt.Sprintf(`{"serverAddr":"127.0.0.1","serverPort":%d,"auth":{"token":%q},"proxies":[{"name":"w3-tcp","localIP":"127.0.0.1","localPort":%d,"remotePort":%d}]}`, bind, token, port, remote)
		created := s.call("POST", "/config-import/confirm", obj{"node_id": v.client.NodeID, "name": "w3-frpc", "content": client, "tunnels": []obj{{"index": 0}}}, 201)
		v.frpcID = created["instance_id"].(string)
		v.tunnelID = created["tunnel_ids"].([]any)[0].(string)
		for _, id := range []string{v.frpsID, v.frpcID} {
			if got := s.call("GET", "/instances/"+id, nil, 200)["desired_state"]; got != "stopped" {
				t.Fatalf("imported instance did not start stopped: %v", got)
			}
			s.call("POST", "/instances/"+id+"/control", obj{"action": "start"}, 202)
			s.synced(id, 0)
		}
	} else {
		v.frpsID = s.call("POST", "/frps", obj{"node_id": v.side.NodeID, "name": "w3-frps", "public_host": "127.0.0.1", "bind_addr": "127.0.0.1", "bind_port": frptest.Port(t), "auth_token": token, "options": obj{"proxy_bind_addr": "127.0.0.1"}}, 201)["id"].(string)
		v.frpcID = s.call("POST", "/frpc", obj{"node_id": v.client.NodeID, "frps_id": v.frpsID}, 201)["id"].(string)
		s.synced(v.frpsID, 0)
		s.synced(v.frpcID, 0)
		v.tunnelID = s.call("POST", "/tunnels", obj{"frpc_id": v.frpcID, "type": "tcp", "name": "w3-tcp", "local_ip": "127.0.0.1", "local_port": port, "remote_port": remote}, 201)["id"].(string)
	}
	v.trafficURL = fmt.Sprintf("http://127.0.0.1:%d", remote)
	s.traffic(v.trafficURL)
	return v
}

func (s *binarySite) traffic(addr string) {
	frptest.Eventually(s.t, "官方 frps/frpc 代理真实 HTTP 流量", func() bool { return transferW3(addr) })
}

func transferW3(addr string) bool {
	c := &http.Client{Timeout: 600 * time.Millisecond}
	req, err := http.NewRequest(http.MethodGet, addr, nil)
	if err != nil {
		return false
	}
	req.Close = true // frps finalizes the byte count when the proxy connection closes.
	res, err := c.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	return err == nil && res.StatusCode == 200 && string(b) == "w3-real-tunnel"
}

func (s *binarySite) sql() *store.DB {
	db, err := store.Open(s.t.Context(), filepath.Join(s.dir, "zfrp.db"))
	mustW3(s.t, err)
	return db
}

func scalarW3(t *testing.T, db *store.DB, query string, args ...any) string {
	t.Helper()
	var value string
	mustW3(t, db.QueryRowContext(t.Context(), query, args...).Scan(&value))
	return value
}

func (s *binarySite) status(path string) int { status, _ := s.api("GET", path, nil); return status }

func (s *binarySite) rejected(v identityW3) {
	ctx, cancel := context.WithTimeout(s.t.Context(), 5*time.Second)
	defer cancel()
	ws, response, err := websocket.Dial(ctx, "ws://"+s.addr+"/api/v1/agent/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + v.NodeID + "." + v.Secret}}})
	if ws != nil {
		_ = ws.CloseNow()
	}
	if err == nil || response == nil || response.StatusCode != 401 {
		s.t.Fatal("恢复前吊销的旧节点凭证重新生效")
	}
}

func (s *binarySite) websocket() *websocket.Conn {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(s.t.Context(), 5*time.Second)
	defer cancel()
	u, err := url.Parse(s.base() + "/api/v1/ws")
	mustW3(s.t, err)
	h := http.Header{"Origin": {s.base()}}
	for _, c := range s.client.Jar.Cookies(u) {
		h.Add("Cookie", c.String())
	}
	ws, _, err := websocket.Dial(ctx, "ws://"+s.addr+"/api/v1/ws", &websocket.DialOptions{HTTPHeader: h})
	mustW3(s.t, err)
	s.t.Cleanup(func() { _ = ws.CloseNow() })
	return ws
}

func (s *binarySite) expectWS(ws *websocket.Conn, kind, topic, contains string) []byte {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(s.t.Context(), 10*time.Second)
	defer cancel()
	for {
		_, raw, err := ws.Read(ctx)
		mustW3(s.t, err)
		var v struct {
			Type  string
			Topic string
		}
		mustW3(s.t, json.Unmarshal(raw, &v))
		if v.Type == "error" {
			s.t.Fatalf("实时订阅失败：%s", raw)
		}
		if v.Type == kind && v.Topic == topic && bytes.Contains(raw, []byte(contains)) {
			return raw
		}
	}
}

func validMonthRule(s *binarySite) {
	s.t.Helper()
	rule := s.call("POST", "/alert-rules", obj{"name": "w3-month", "type": "traffic_threshold", "channel_ids": []string{}, "params": obj{"traffic_period": "month", "traffic_bytes": 1}}, 201)
	if rule["source_status"] != "ok" {
		s.t.Fatalf("统计月告警未接到统计模块：%v", rule["source_status"])
	}
}

func waitAlertW3(s *binarySite, ruleType string, timeout time.Duration, generate func()) {
	s.t.Helper()
	for end := time.Now().Add(timeout); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		if generate != nil {
			generate()
		}
		status, raw := s.api("GET", "/alert-events", nil)
		var page struct {
			Items []struct {
				RuleType string `json:"rule_type"`
				Status   string `json:"status"`
			}
		}
		if status != 200 || json.Unmarshal(raw, &page) != nil {
			continue
		}
		for _, event := range page.Items {
			if event.RuleType == ruleType && event.Status == "firing" {
				return
			}
		}
	}
	s.t.Errorf("真实输入未触发告警 %s", ruleType)
}

func (s *binarySite) holdSlowRequest() *bufio.Reader {
	s.t.Helper()
	conn, err := net.DialTimeout("tcp", s.addr, 5*time.Second)
	mustW3(s.t, err)
	s.t.Cleanup(func() { _ = conn.Close() })
	mustW3(s.t, conn.SetDeadline(time.Now().Add(30*time.Second)))
	_, err = fmt.Fprintf(conn, "POST /api/v1/auth/login HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: 128\r\nExpect: 100-continue\r\n\r\n", s.addr)
	mustW3(s.t, err)
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, nil)
	mustW3(s.t, err)
	if response.StatusCode != http.StatusContinue {
		s.t.Fatalf("未观测到慢请求开始读入请求体: HTTP %d", response.StatusCode)
	}
	return reader
}

func TestE2ERestoreReconnectAfterNewPanelSetup(t *testing.T) {
	src := binaryW3(t)
	panel := src.panel()
	src.setupAccount()
	upstream, err := url.Parse(src.base())
	mustW3(t, err)
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	status := make(chan int, 64)
	proxy.ModifyResponse = func(r *http.Response) error {
		if r.Request.URL.Path == "/api/v1/agent/ws" {
			select {
			case status <- r.StatusCode:
			default:
			}
		}
		return nil
	}
	observer := httptest.NewServer(proxy)
	t.Cleanup(observer.Close)
	waitStatus := func(want int) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		for {
			select {
			case n := <-status:
				if n == want {
					return
				}
			case <-ctx.Done():
				t.Fatalf("agent did not receive HTTP %d", want)
			}
		}
	}
	stateDir := t.TempDir()
	src.spawn("agent", "ZFRP_AGENT_DIR="+stateDir, "ZFRP_PANEL_URL="+observer.URL, "ZFRP_ALLOW_INSECURE=true", "ZFRP_ENROLL_CODE="+src.enroll(obj{"node_name": "restore-reconnect", "role": "frpc"}))
	waitStatus(http.StatusSwitchingProtocols)
	ident := readIdentity(stateDir)
	if ident.NodeID == "" {
		t.Fatal("agent did not persist its enrolled identity")
	}
	src.online(ident.NodeID, true)
	phrase := rand.Text()
	var backupID string
	frptest.Eventually(t, "面板接受备份任务", func() bool {
		code, raw := src.api("POST", "/backups", obj{"passphrase": phrase})
		if code == 503 || code == 409 {
			return false
		}
		if code != 202 {
			t.Fatalf("backup HTTP %d: %s", code, raw)
		}
		var res struct{ ID string }
		mustW3(t, json.Unmarshal(raw, &res))
		backupID = res.ID
		return true
	})
	var archive []byte
	frptest.Eventually(t, "备份可下载", func() bool {
		code, raw := src.api("GET", "/backups/"+backupID+"/download", nil)
		if code == 200 {
			archive = raw
		}
		return len(archive) > 0
	})
	panel.stop(t)
	fresh := binaryW3(t)
	fresh.addr = src.addr
	fresh.panel()
	waitStatus(http.StatusServiceUnavailable)
	fresh.setupAccount()
	waitStatus(http.StatusUnauthorized)
	var payload bytes.Buffer
	form := multipart.NewWriter(&payload)
	mustW3(t, form.WriteField("admin_password", fresh.password))
	mustW3(t, form.WriteField("passphrase", phrase))
	file, err := form.CreateFormFile("file", "restore.zfrpbak")
	mustW3(t, err)
	_, err = file.Write(archive)
	mustW3(t, err)
	mustW3(t, form.Close())
	if got, raw := fresh.request("POST", "/api/v1/backups/restore", form.FormDataContentType(), &payload); got != 202 {
		t.Fatalf("restore HTTP %d: %s", got, raw)
	}
	waitStatus(http.StatusSwitchingProtocols)
	frptest.Eventually(t, "备份管理员生效且恢复使当前会话失效", func() bool { return fresh.status("/auth/me") == 401 })
	fresh.password = src.password
	fresh.login()
	fresh.online(ident.NodeID, true)
	if readIdentity(stateDir) != ident {
		t.Fatal("reconnect replaced the restored credential")
	}
}

func TestE2EStage3Restore(t *testing.T) {
	s := binaryW3(t)
	panel := s.panel()
	s.setupAccount()
	empty := s.call("GET", "/overview", nil, 200)
	if amount, ok := empty["traffic_today"].(map[string]any); !ok || amount["bytes_in"] != float64(0) || amount["bytes_out"] != float64(0) {
		t.Fatalf("空流量与 OpenAPI 不符：%v", empty)
	}
	system := s.call("GET", "/system/info", nil, 200)
	started := system["started_at"]
	_, err := time.Parse(time.RFC3339Nano, started.(string))
	mustW3(t, err)
	if version, ok := system["schema_version"].(float64); !ok || version <= 0 {
		t.Fatalf("系统信息缺少实际迁移版本：%v", system)
	}
	v := s.provision(rand.Text(), true)
	frptest.Eventually(t, "总览与真实设备、实例和隧道状态一致", func() bool {
		stat, raw := s.api("GET", "/overview", nil)
		var o struct {
			Nodes               struct{ Total, Online int }
			Frps, Frpc, Tunnels struct{ Total, Running int }
			RecentEvents        []json.RawMessage `json:"recent_events"`
		}
		return stat == 200 && json.Unmarshal(raw, &o) == nil && o.Nodes.Total == 2 && o.Nodes.Online == 2 && o.Frps.Total == 1 && o.Frps.Running == 1 && o.Frpc.Total == 1 && o.Frpc.Running == 1 && o.Tunnels.Total == 1 && o.Tunnels.Running == 1 && len(o.RecentEvents) > 0
	})
	s.call("POST", "/upgrades", obj{"version": "999.999.999", "instance_ids": []string{v.frpcID}, "allow_untested": true}, 409)
	if list := s.call("GET", "/upgrades", nil, 200); list["total"] != float64(0) {
		t.Fatal("未知版本不应创建任务")
	}
	validMonthRule(s)
	// Wait through one real collector interval and verify the monthly rule
	// fires from the bytes sent through the provisioned tunnel.
	waitAlertW3(s, "traffic_threshold", 48*time.Second, func() { transferW3(v.trafficURL) })
	trafficQuery := url.Values{"frps_id": {v.frpsID}, "tunnel_id": {v.tunnelID}, "from": {time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)}, "to": {time.Now().Add(time.Minute).UTC().Format(time.RFC3339)}}
	amount := s.call("GET", "/stats/traffic?"+trafficQuery.Encode(), nil, 200)["total"].(map[string]any)
	if amount["bytes_in"].(float64) <= 0 || amount["bytes_out"].(float64) <= 0 {
		t.Fatalf("no traffic attributed to imported instances: %v", amount)
	}
	s.call("POST", "/alert-rules", obj{"name": "w3-auth", "type": "login_failed", "channel_ids": []string{}, "params": obj{"failure_count": 1}}, 201)
	s.call("POST", "/auth/login", obj{"username": "w3-test", "password": rand.Text()}, 401)
	waitAlertW3(s, "login_failed", 10*time.Second, nil)
	v.device.stop(t)
	s.online(v.client.NodeID, false)
	// Seed exact pre-restore states that would otherwise require racing the live workers.
	db := s.sql()
	now := time.Now().UnixMilli()
	future := time.Now().Add(time.Hour).UnixMilli()
	_, err = db.Exec(`INSERT INTO node_commands(id,node_id,type,payload_enc,status,created_at,expires_at,instance_id) VALUES('cmd_w3_pending',?,'instance.upgrade',x'00','pending',?,?,?)`, v.client.NodeID, now, future, v.frpcID)
	mustW3(t, err)
	_, err = db.Exec(`INSERT INTO alert_events(id,rule_type,target_type,target_id,status,message,fired_at,resolved_at) VALUES('evt_w3_old','login_failed','panel','panel','resolved','fixture',?,?)`, now, now)
	mustW3(t, err)
	_, err = db.Exec(`INSERT INTO alert_deliveries(id,event_id,kind,status,created_at,next_attempt_at) VALUES('dlv_w3_pending','evt_w3_old','firing','pending',?,?)`, now, future)
	mustW3(t, err)
	_, err = db.Exec(`INSERT INTO upgrade_jobs(id,target_version,status,created_at) VALUES('job_w3_open','0.72.2','running',?)`, now)
	mustW3(t, err)
	_, err = db.Exec(`INSERT INTO upgrade_item_runs(job_id,instance_id,node_id,instance_name,node_name,from_version,status,updated_at,command_id,open_command_id) VALUES('job_w3_open',?,?, 'frpc','w3-frpc','0.72.1','switching',?,'cmd_w3_pending','cmd_w3_pending')`, v.frpcID, v.client.NodeID, now)
	mustW3(t, err)
	mustW3(t, db.Close())
	phrase := rand.Text()
	var id string
	frptest.Eventually(t, "备份登记与任务就绪", func() bool {
		status, raw := s.api("POST", "/backups", obj{"passphrase": phrase})
		if status == 503 || status == 409 {
			return false
		}
		if status != 202 {
			t.Fatalf("创建备份 HTTP %d: %s", status, raw)
		}
		var b obj
		mustW3(t, json.Unmarshal(raw, &b))
		id = b["id"].(string)
		return true
	})
	var archive []byte
	frptest.Eventually(t, "下载真实备份归档", func() bool {
		status, raw := s.api("GET", "/backups/"+id+"/download", nil)
		if status == 200 {
			archive = raw
		}
		return len(archive) > 0
	})
	path := filepath.Join(t.TempDir(), "restore.zfrpbak")
	mustW3(t, os.WriteFile(path, archive, 0600))
	nodePath := "/nodes/" + v.client.NodeID
	s.call("PATCH", nodePath, obj{"name": "w3-changed"}, 200)
	s.call("PATCH", "/frpc/"+v.frpcID, obj{"name": "w3-changed-client"}, 200)
	s.call("POST", nodePath+"/credential/revoke", nil, 204)
	var payload bytes.Buffer
	form := multipart.NewWriter(&payload)
	mustW3(t, form.WriteField("admin_password", s.password))
	mustW3(t, form.WriteField("passphrase", phrase))
	part, err := form.CreateFormFile("file", "restore.zfrpbak")
	mustW3(t, err)
	_, err = part.Write(archive)
	mustW3(t, err)
	mustW3(t, form.Close())
	// Keep an unrelated HTTP request in flight until the forced close at the
	// end of the production drain window. The CLI must still restart in-process.
	slow := s.holdSlowRequest()
	status, raw := s.request("POST", "/api/v1/backups/restore", form.FormDataContentType(), &payload)
	if status != 202 {
		t.Fatalf("在线恢复 HTTP %d: %s", status, raw)
	}
	if _, err := slow.ReadByte(); err == nil {
		t.Fatal("慢请求意外成功结束，而非停机超时后断开")
	} else if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		t.Fatal("停机超时后没有关闭慢请求")
	}
	frptest.Eventually(t, "在线恢复使旧会话失效并重启", func() bool { return s.status("/auth/me") == 401 })
	s.login()
	if s.call("GET", "/system/info", nil, 200)["started_at"] == started {
		t.Fatal("面板没有执行进程内重启")
	}
	checkRestored := func() {
		for path, name := range map[string]string{"/frps/" + v.frpsID: "w3-frps", "/frpc/" + v.frpcID: "w3-frpc", "/tunnels/" + v.tunnelID: "w3-tcp"} {
			if got := s.call("GET", path, nil, 200)["name"]; got != name {
				t.Fatalf("imported object not restored: %s: %v", path, got)
			}
		}
		if got := s.call("GET", nodePath, nil, 200)["name"]; got != "w3-frpc" {
			t.Fatalf("快照未恢复：%v", got)
		}
		db := s.sql()
		defer db.Close()
		for _, check := range []struct{ q, want string }{
			{`SELECT status||':'||error_code FROM node_commands WHERE id='cmd_w3_pending'`, "expired:restored"},
			{`SELECT status||':'||(next_attempt_at IS NULL AND last_error LIKE '备份恢复后%') FROM alert_deliveries WHERE id='dlv_w3_pending'`, "failed:1"},
			{`SELECT status||':'||(open_command_id IS NULL AND error_code='restored') FROM upgrade_item_runs WHERE job_id='job_w3_open'`, "failed:1"},
		} {
			if got := scalarW3(t, db, check.q); got != check.want {
				t.Fatalf("恢复后处理未生效：%s => %q，应为 %q", check.q, got, check.want)
			}
		}
		s.rejected(v.client)
	}
	checkRestored()
	device := s.launchAgent(v.frpcDir, s.enroll(obj{"node_id": v.client.NodeID}))
	s.online(v.client.NodeID, true)
	s.traffic(v.trafficURL)
	device.stop(t)
	s.online(v.client.NodeID, false)
	s.call("PATCH", nodePath, obj{"name": "w3-offline-changed"}, 200)
	s.call("PATCH", "/frps/"+v.frpsID, obj{"name": "w3-offline-changed-server"}, 200)
	panel.stop(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := s.command(ctx, []string{"restore-offline", path})
	cmd.Stdin = strings.NewReader(phrase + "\n")
	if raw, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("离线恢复失败：%v: %s", err, raw)
	}
	s.panel()
	if s.status("/auth/me") != 401 {
		t.Fatal("离线恢复未使旧会话失效")
	}
	s.login()
	checkRestored()
	s.launchAgent(v.frpcDir, s.enroll(obj{"node_id": v.client.NodeID}))
	s.online(v.client.NodeID, true)
	s.traffic(v.trafficURL)
}

func TestE2EStage3Logs(t *testing.T) {
	s := binaryW3(t)
	panel := s.panel()
	s.setupAccount()
	oldToken, newToken := rand.Text(), rand.Text()
	v := s.provision(oldToken, false)
	// Reopen the existing logs so golib's existing-file path uses O_APPEND.
	// Every synthetic write below also verifies the actual frozen writer's fd.
	v.server.stop(t)
	v.device.stop(t)
	s.online(v.side.NodeID, false)
	s.online(v.client.NodeID, false)
	v.server = s.launchAgent(v.frpsDir, "")
	v.device = s.launchAgent(v.frpcDir, "")
	s.online(v.side.NodeID, true)
	s.online(v.client.NodeID, true)
	s.traffic(v.trafficURL)
	frpsLogs := filepath.Join(v.frpsDir, "instances", v.frpsID, "logs", "frp.log")
	frpcLogs := filepath.Join(v.frpcDir, "instances", v.frpcID, "logs", "frp.log")
	adminBytes, err := os.ReadFile(filepath.Join(v.frpsDir, "instances", v.frpsID, "admin-password"))
	mustW3(t, err)
	if len(adminBytes) == 0 {
		t.Fatal("没有持久化管理口令")
	}

	getLogs := func(id, marker string) []byte {
		t.Helper()
		var found []byte
		frptest.Eventually(t, "历史日志包含 "+marker, func() bool {
			status, raw := s.api("GET", "/instances/"+id+"/logs?limit=100", nil)
			if status == 200 && bytes.Contains(raw, []byte(marker)) {
				found = raw
				return true
			}
			return false
		})
		if bytes.Contains(found, []byte(oldToken)) || bytes.Contains(found, []byte(newToken)) || bytes.Contains(found, adminBytes) {
			t.Fatal("历史接口泄露轮换前后的 token")
		}
		return found
	}
	getLogs(v.frpcID, "login to server success")
	getLogs(v.frpsID, "frps started")
	appendLogs := func(path, marker, token string) {
		t.Helper()
		agent := v.server
		if path == frpcLogs {
			agent = v.device
		}
		appendLogW3(t, agent, path, marker, token)
	}
	live := func(id string) *websocket.Conn {
		t.Helper()
		ws := s.websocket()
		s.expectWS(ws, "ready", "", "")
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		topic := "logs:" + id
		mustW3(t, wsjson.Write(ctx, ws, obj{"type": "subscribe", "request_id": "w3-live", "topics": []string{topic}}))
		s.expectWS(ws, "subscribed", topic, "")
		return ws
	}
	assertLive := func(ws *websocket.Conn, id, marker string) {
		t.Helper()
		raw := s.expectWS(ws, "event", "logs:"+id, marker)
		if !bytes.Contains(raw, []byte("[REDACTED]")) || bytes.Contains(raw, []byte(oldToken)) || bytes.Contains(raw, []byte(newToken)) || bytes.Contains(raw, adminBytes) {
			t.Fatal("实时日志没有正确遮盖 token")
		}
	}
	serverWS := live(v.frpsID)
	appendLogs(frpsLogs, "w3-live-before-rotate", oldToken)
	assertLive(serverWS, v.frpsID, "w3-live-before-rotate")
	appendLogs(frpsLogs, "w3-admin-secret", string(adminBytes))
	assertLive(serverWS, v.frpsID, "w3-admin-secret")
	getLogs(v.frpsID, "w3-admin-secret")
	beforeServer, beforeClient := s.synced(v.frpsID, 0), s.synced(v.frpcID, 0)
	s.call("POST", "/frps/"+v.frpsID+"/rotate-token", obj{"auth_token": newToken}, 202)
	s.synced(v.frpsID, beforeServer)
	s.synced(v.frpcID, beforeClient)
	s.traffic(v.trafficURL)
	appendLogs(frpsLogs, "w3-old-value-after-rotate", oldToken)
	appendLogs(frpsLogs, "w3-new-value-after-rotate", newToken)
	assertLive(serverWS, v.frpsID, "w3-old-value-after-rotate")
	// Both rows may be delivered in one frame. The history probe separately
	// requires both and checks that neither literal appears.
	getLogs(v.frpsID, "w3-new-value-after-rotate")
	clientWS := live(v.frpcID)
	appendLogs(frpcLogs, "w3-frpc-new-value", newToken)
	assertLive(clientWS, v.frpcID, "w3-frpc-new-value")
	_ = serverWS.CloseNow()
	v.device.stop(t)
	s.online(v.client.NodeID, false)
	mustW3(t, os.Rename(frpcLogs, filepath.Join(filepath.Dir(frpcLogs), "frp.20260108-010203.log")))
	mustW3(t, os.WriteFile(frpcLogs, nil, 0600))
	device := s.launchAgent(v.frpcDir, "")
	v.device = device
	s.online(v.client.NodeID, true)
	s.expectWS(clientWS, "subscribed", "logs:"+v.frpcID, "")
	s.traffic(v.trafficURL)
	appendLogs(frpcLogs, "w3-frpc-live-after-reconnect", oldToken)
	assertLive(clientWS, v.frpcID, "w3-frpc-live-after-reconnect")
	getLogs(v.frpcID, "w3-frpc-new-value")
	_ = clientWS.CloseNow()
	panel.stop(t)
	s.panel()
	s.online(v.client.NodeID, true)
	s.online(v.side.NodeID, true)
	getLogs(v.frpsID, "w3-old-value-after-rotate")
	clientWS = live(v.frpcID)
	appendLogs(frpcLogs, "w3-frpc-old-value-after-restarts", oldToken)
	assertLive(clientWS, v.frpcID, "w3-frpc-old-value-after-restarts")
	s.traffic(v.trafficURL)
	// Corrupt only the client registry, then restart the real agent. The old
	// unredacted fixture is still on disk, so rebuilding from current token
	// would be unsafe; the client can still serve traffic and frps still logs.
	_ = clientWS.CloseNow()
	device.stop(t)
	s.online(v.client.NodeID, false)
	secretsPath := filepath.Join(filepath.Dir(filepath.Dir(frpcLogs)), "log-secrets.json")
	marker := []byte("{damaged log credential registry")
	mustW3(t, os.WriteFile(secretsPath, marker, 0600))
	s.launchAgent(v.frpcDir, "")
	s.online(v.client.NodeID, true)
	s.traffic(v.trafficURL)
	failure := s.call("GET", "/instances/"+v.frpcID+"/logs", nil, 502)
	if failure["error"].(map[string]any)["code"] != "log_secrets_unavailable" {
		t.Fatalf("损坏后日志接口未报告凭据不可用: %v", failure)
	}
	ws := s.websocket()
	s.expectWS(ws, "ready", "", "")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	topic := "logs:" + v.frpcID
	mustW3(t, wsjson.Write(ctx, ws, obj{"type": "subscribe", "request_id": "w3-corrupt", "topics": []string{topic}}))
	var reply struct {
		Type, Topic string
		Error       struct{ Code string }
	}
	mustW3(t, wsjson.Read(ctx, ws, &reply))
	if reply.Type != "error" || reply.Topic != topic || reply.Error.Code != "log_secrets_unavailable" {
		t.Fatalf("损坏后实时日志未拒绝订阅: %+v", reply)
	}
	got, err := os.ReadFile(secretsPath)
	mustW3(t, err)
	if !bytes.Equal(got, marker) {
		t.Fatal("损坏的历史文件被当前凭据覆盖")
	}
	getLogs(v.frpsID, "w3-old-value-after-rotate")
}

func TestE2EStage3BeforeMigration(t *testing.T) {
	s := binaryW3(t)
	cfg := config.Server{DataDir: s.dir}
	_, err := loadSecrets(cfg)
	mustW3(t, err)
	// The old schema differs by a real additive migration. Seed with the
	// existing migration hashes, then remove the last delivery-state changes.
	db := s.sql()
	_, err = db.Migrate(t.Context())
	mustW3(t, err)
	_, err = db.Exec(`DROP INDEX idx_alert_deliveries_pending_created;
		ALTER TABLE alert_channels DROP COLUMN error_sticky;
		ALTER TABLE alert_channels DROP COLUMN fresh_until;
		ALTER TABLE alert_channels DROP COLUMN split_until;
		ALTER TABLE alert_deliveries DROP COLUMN smtp_delivered;
		ALTER TABLE alert_deliveries DROP COLUMN force_single;
		DELETE FROM schema_migrations WHERE version=266;`)
	mustW3(t, err)
	prior := scalarW3(t, db, `SELECT count(*) FROM schema_migrations`)
	mustW3(t, db.Close())
	mustW3(t, os.WriteFile(cfg.BackupDir(), []byte("non-directory"), 0600))
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	out, err := s.command(ctx, []string{"server"}).CombinedOutput()
	if err == nil || ctx.Err() != nil || !bytes.Contains(out, []byte("迁移前备份失败，数据库未升级")) {
		t.Fatalf("备份失败后面板没有明确退出: %v: %s", err, out)
	}
	db = s.sql()
	if n := scalarW3(t, db, `SELECT count(*) FROM schema_migrations`); n != prior {
		t.Fatalf("备份失败却修改了迁移记录: %s → %s", prior, n)
	}
	if n := scalarW3(t, db, `SELECT count(*) FROM pragma_table_info('alert_deliveries') WHERE name='force_single'`); n != "0" {
		t.Fatal("备份失败却改变了旧表")
	}
	mustW3(t, db.Close())
	mustW3(t, os.Remove(cfg.BackupDir()))
	s.panel()
	frptest.Eventually(t, "迁移前自动归档已登记", func() bool {
		db := s.sql()
		defer db.Close()
		return scalarW3(t, db, `SELECT count(*) FROM schema_migrations WHERE version=266`) == "1" &&
			scalarW3(t, db, `SELECT count(*) FROM backups WHERE trigger='pre_migration' AND status='succeeded'`) == "1"
	})
	files, err := filepath.Glob(filepath.Join(cfg.BackupDir(), "*.zfrpbak"))
	mustW3(t, err)
	if len(files) != 1 {
		t.Fatalf("预计一个真实迁移前归档，得到 %d 个", len(files))
	}
}
