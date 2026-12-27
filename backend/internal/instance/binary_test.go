package instance_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin"
	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin/frptest"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

// 在隔离的 Linux 测试容器中运行：先构建 ./cmd/zfrp 到临时路径，再用
// ZFRP_E2E_BINARY=<binary> go test -count=1 -run ^TestE2EO2$ ./internal/instance。
// 只启动本测试的子进程和回环端口；面板及 agent 都使用发布用的 CLI 入口。
func TestE2EO2(t *testing.T) {
	bin := os.Getenv("ZFRP_E2E_BINARY")
	if bin == "" {
		t.Skip("设置 ZFRP_E2E_BINARY 运行进程级联调")
	}
	b := &binarySite{t: t, bin: bin, panelDir: t.TempDir(), serverDir: t.TempDir(), clientDir: t.TempDir()}
	// 复用 Go 测试使用的官方安装包缓存；每个 agent 仍校验自己的安装目录。
	asset := frptest.Asset(t)
	for _, dir := range []string{b.serverDir, b.clientDir} {
		versions, err := frpbin.New(filepath.Join(dir, "versions"), nil)
		if err != nil {
			t.Fatal(err)
		}
		if e := versions.Ensure(t.Context(), asset, nil); e != nil {
			t.Fatal(e)
		}
	}
	b.addr = fmt.Sprintf("127.0.0.1:%d", frptest.Port(t))
	jar, _ := cookiejar.New(nil)
	b.http = &http.Client{Jar: jar, Timeout: 3 * time.Second}
	b.setup = rand.Text()
	panel := b.panel()
	b.call("POST", "/auth/setup", obj{"setup_token": b.setup, "username": "o2-test", "password": rand.Text()}, 201)
	relay := newBinaryRelay(t, "http://"+b.addr)
	side := b.agent(b.serverDir, "http://"+b.addr, b.code(obj{"node_name": "o2-s", "role": "frps"}))
	device := b.agent(b.clientDir, relay.URL, b.code(obj{"node_name": "o2-c", "role": "frpc"}))
	serverNode, clientNode := b.online(b.serverDir), b.online(b.clientDir)
	port := frptest.Port(t)
	serverID := b.call("POST", "/frps", obj{"node_id": serverNode, "name": "o2-frps", "public_host": "127.0.0.1", "bind_addr": "127.0.0.1", "bind_port": port}, 201)["id"].(string)
	addClient := func() string {
		return b.call("POST", "/frpc", obj{"node_id": clientNode, "frps_id": serverID}, 201)["id"].(string)
	}
	clientID := addClient()
	b.synced(serverID)
	b.synced(clientID)
	b.loggedIn(clientID)
	frptest.Eventually(t, "实时状态不等待下一次全量上报", func() bool { return relay.partial.Load() > 0 })
	t.Log("真实面板下发，两种官方 frp 均运行；frpc 已登录 frps")

	// 阻断 agent 到面板的连接，不影响 frpc 到 frps 的本地连接。
	relay.block(true)
	b.waitOnline(clientNode, false)
	before := b.call("GET", "/instances/"+clientID, nil, 200)["sync"].(map[string]any)["applied_revision"]
	b.call("POST", "/instances/"+clientID+"/redeploy", nil, 202)
	if got := b.call("GET", "/instances/"+clientID, nil, 200)["sync"].(map[string]any)["applied_revision"]; got != before {
		t.Fatal("断网期间不应下发新配置")
	}
	relay.block(false)
	b.waitOnline(clientNode, true)
	frptest.Eventually(t, "重连后补发修订", func() bool {
		return b.call("GET", "/instances/"+clientID, nil, 200)["sync"].(map[string]any)["applied_revision"].(float64) > before.(float64)
	})
	b.synced(clientID)

	panel.stop(syscall.SIGTERM)
	device.stop(syscall.SIGKILL)
	b.archiveLog(clientID)
	device = b.agent(b.clientDir, relay.URL, "")
	b.loggedIn(clientID)
	panel = b.panel()
	b.waitOnline(serverNode, true)
	b.waitOnline(clientNode, true)
	b.synced(clientID)
	t.Log("断网补发成功；面板停机时 SIGKILL 后重启 agent，frpc 已重新登录，面板重启后双方重新对账")

	// 扣住真实 agent 已持久化的结果。吊销会关闭面板一端，因此放行时该帧没有到达面板；
	// 这里只验证断连与新凭证重放。已到达面板的旧消息由 node 的 TestRevokedReplyRejected、
	// TestOldCredentialCannotWriteAfterFenceTimeout 及本包 TestCancelledHandlerWritesNothing 覆盖。
	held := relay.holdResult()
	b.call("POST", "/instances/"+clientID+"/control", obj{"action": "restart"}, 202)
	var cmd string
	select {
	case result := <-held:
		if result.Error != nil || result.ReplyTo == "" {
			t.Fatal("未截获成功的真实命令结果")
		}
		cmd = result.ReplyTo
	case <-time.After(20 * time.Second):
		t.Fatal("没有收到在途命令结果")
	}
	_, secret := b.identity(b.clientDir)
	b.call("POST", "/nodes/"+clientNode+"/credential/revoke", nil, 204)
	b.rejected(clientNode, secret)
	b.waitOnline(clientNode, false)
	relay.releaseResult()
	if got := b.commandStatus(cmd); got != "sent" {
		t.Fatalf("旧凭证的结果不应结束在途命令: %s", got)
	}
	device.stop(syscall.SIGTERM)
	device = b.agent(b.clientDir, relay.URL, b.code(obj{"node_id": clientNode}))
	b.waitOnline(clientNode, true)
	frptest.Eventually(t, "重新接入后重放已执行的结果", func() bool { return b.commandStatus(cmd) == "succeeded" })
	t.Log("吊销断开旧结果的传输；通过新凭证重新接入后，真实 agent 重发已持久化的结果")

	b.call("DELETE", "/frpc/"+clientID, nil, 202)
	frptest.Eventually(t, "在线删除后移除记录和目录", func() bool {
		return b.getStatus("/frpc/"+clientID) == 404 && b.absent(clientID)
	})
	clientID = addClient()
	b.synced(clientID)
	b.loggedIn(clientID)
	_, secret = b.identity(b.clientDir)
	relay.block(true)
	b.waitOnline(clientNode, false)
	b.call("DELETE", "/frpc/"+clientID, nil, 202)
	b.call("POST", "/nodes/"+clientNode+"/detach", obj{"confirm_name": "o2-c"}, 204)
	b.rejected(clientNode, secret)
	if b.absent(clientID) || b.getStatus("/frpc/"+clientID) != 404 {
		t.Fatal("解除管理应该只清面板记录，保留设备目录")
	}
	b.call("DELETE", "/nodes/"+clientNode+"/orphans/"+clientID, nil, 409)
	device.stop(syscall.SIGTERM)
	b.archiveLog(clientID)
	relay.block(false)
	device = b.agent(b.clientDir, relay.URL, b.code(obj{"node_id": clientNode}))
	b.waitOnline(clientNode, true)
	b.loggedIn(clientID)
	items := b.call("GET", "/nodes/"+clientNode+"/orphans", nil, 200)["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["instance_id"] != clientID || items[0].(map[string]any)["detached_at"] != nil || b.absent(clientID) {
		t.Fatal("重新接入后，应保留待确认移除的遗留实例")
	}
	frptest.Eventually(t, "遗留实例事件写入真实节点事件库", func() bool {
		events := b.call("GET", "/events?node_id="+clientNode+"&instance_id="+clientID, nil, 200)["items"].([]any)
		for _, e := range events {
			if e.(map[string]any)["type"] == "instance.orphan_found" {
				return true
			}
		}
		return false
	})
	b.call("DELETE", "/nodes/"+clientNode+"/orphans/"+clientID, nil, 202)
	frptest.Eventually(t, "手动确认后才移除遗留实例", func() bool {
		return b.absent(clientID) && len(b.call("GET", "/nodes/"+clientNode+"/orphans", nil, 200)["items"].([]any)) == 0
	})
	t.Log("在线删除和离线解除管理通过，旧凭证立即失效，遗留实例仅在手动确认后移除")
	device.stop(syscall.SIGTERM)
	side.stop(syscall.SIGTERM)
	panel.stop(syscall.SIGTERM)
}

type binarySite struct {
	t                              *testing.T
	bin, addr, setup               string
	panelDir, serverDir, clientDir string
	http                           *http.Client
}

type binaryProcess struct {
	t    *testing.T
	cmd  *exec.Cmd
	done chan error
	once sync.Once
}

func (b *binarySite) spawn(sub string, env ...string) *binaryProcess {
	b.t.Helper()
	log, err := os.CreateTemp(b.t.TempDir(), sub)
	if err != nil {
		b.t.Fatal(err)
	}
	cmd := exec.Command(b.bin, sub)
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "ZFRP_") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(cmd.Env, env...)
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		b.t.Fatal(err)
	}
	log.Close()
	p := &binaryProcess{t: b.t, cmd: cmd, done: make(chan error, 1)}
	go func() { p.done <- cmd.Wait() }()
	b.t.Cleanup(func() {
		p.stop(syscall.SIGTERM)
		if b.t.Failed() {
			if raw, err := os.ReadFile(log.Name()); err == nil {
				b.t.Logf("%s 日志:\n%s", sub, raw)
			}
		}
	})
	return p
}

func (p *binaryProcess) stop(sig syscall.Signal) {
	p.once.Do(func() {
		_ = p.cmd.Process.Signal(sig)
		select {
		case <-p.done:
		case <-time.After(12 * time.Second):
			_ = p.cmd.Process.Kill()
			<-p.done
			p.t.Error("测试子进程停止超时")
		}
	})
}

func (b *binarySite) panel() *binaryProcess {
	p := b.spawn("server", "ZFRP_LISTEN="+b.addr, "ZFRP_DATA_DIR="+b.panelDir, "ZFRP_SETUP_TOKEN="+b.setup, "ZFRP_PUBLIC_URL=http://"+b.addr)
	frptest.Eventually(b.t, "面板就绪", func() bool {
		resp, err := b.http.Get("http://" + b.addr + "/readyz")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == 200
	})
	return p
}

func (b *binarySite) agent(dir, panel, code string) *binaryProcess {
	return b.spawn("agent", "ZFRP_AGENT_DIR="+dir, "ZFRP_PANEL_URL="+panel, "ZFRP_ALLOW_INSECURE=true", "ZFRP_ENROLL_CODE="+code)
}

func (b *binarySite) code(v obj) string {
	return b.call("POST", "/enrollments", v, 201)["code"].(string)
}

func (b *binarySite) request(method, path string, payload obj) (int, obj) {
	b.t.Helper()
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			b.t.Fatal(err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(b.t.Context(), method, "http://"+b.addr+"/api/v1"+path, body)
	if err != nil {
		b.t.Fatal(err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.http.Do(req)
	if err != nil {
		b.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	var out obj
	if resp.StatusCode != 204 {
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil && !errors.Is(err, io.EOF) {
			b.t.Fatalf("%s %s: HTTP %d, %v", method, path, resp.StatusCode, err)
		}
	}
	return resp.StatusCode, out
}

func (b *binarySite) call(method, path string, payload obj, want int) obj {
	b.t.Helper()
	got, out := b.request(method, path, payload)
	if got != want {
		b.t.Fatalf("%s %s: HTTP %d，期望 %d，错误 %v", method, path, got, want, out["error"])
	}
	return out
}

func (b *binarySite) getStatus(path string) int {
	status, _ := b.request("GET", path, nil)
	return status
}

func (b *binarySite) identity(dir string) (id, secret string) {
	raw, _ := os.ReadFile(filepath.Join(dir, "identity.json"))
	var ident struct {
		ID     string `json:"node_id"`
		Secret string `json:"secret"`
	}
	_ = json.Unmarshal(raw, &ident)
	return ident.ID, ident.Secret
}

func (b *binarySite) online(dir string) string {
	var id string
	frptest.Eventually(b.t, "设备已接入", func() bool { id, _ = b.identity(dir); return id != "" })
	b.waitOnline(id, true)
	return id
}

func (b *binarySite) waitOnline(id string, online bool) {
	frptest.Eventually(b.t, fmt.Sprintf("节点 %s online=%v", id, online), func() bool {
		n := b.call("GET", "/nodes/"+id, nil, 200)
		return n["online"] == online
	})
}

func (b *binarySite) synced(id string) {
	frptest.Eventually(b.t, "实例已生效并运行", func() bool {
		i := b.call("GET", "/instances/"+id, nil, 200)
		return i["state"] == "running" && i["sync"].(map[string]any)["status"] == "synced"
	})
}

func (b *binarySite) logPath(id string) string {
	return filepath.Join(b.clientDir, "instances", id, "logs", "frp.log")
}

func (b *binarySite) archiveLog(id string) {
	b.t.Helper()
	if err := os.Rename(b.logPath(id), filepath.Join(b.t.TempDir(), "frp.log")); err != nil {
		b.t.Fatal(err)
	}
}

func (b *binarySite) loggedIn(id string) {
	frptest.Eventually(b.t, "本次 frpc 运行已经登录 frps", func() bool {
		raw, _ := os.ReadFile(b.logPath(id))
		return bytes.Contains(raw, []byte("login to server success"))
	})
}

func (b *binarySite) absent(id string) bool {
	_, err := os.Stat(filepath.Join(b.clientDir, "instances", id))
	return os.IsNotExist(err)
}

func (b *binarySite) rejected(id, secret string) {
	b.t.Helper()
	if secret == "" {
		b.t.Fatal("没有真实凭证")
	}
	ctx, cancel := context.WithTimeout(b.t.Context(), 5*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, "ws://"+b.addr+"/api/v1/agent/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + id + "." + secret}}})
	if c != nil {
		c.CloseNow()
	}
	if err == nil || resp == nil || resp.StatusCode != 401 {
		b.t.Fatal("旧凭证没有立即收到 401")
	}
}

func (b *binarySite) commandStatus(id string) string {
	b.t.Helper()
	db, err := store.Open(b.t.Context(), filepath.Join(b.panelDir, "zfrp.db"))
	if err != nil {
		b.t.Fatal(err)
	}
	defer db.Close()
	var status string
	if err := db.QueryRow(`SELECT status FROM node_commands WHERE id = ?`, id).Scan(&status); err != nil {
		b.t.Fatal(err)
	}
	return status
}

// binaryRelay 只控制测试中真实 agent 与真实面板之间的连接，不生成任何业务消息。
type binaryRelay struct {
	*httptest.Server
	mu      sync.Mutex
	offline bool
	active  map[*websocket.Conn]context.CancelFunc
	held    chan protocol.Envelope
	release chan struct{}
	partial atomic.Int64
}

func newBinaryRelay(t *testing.T, address string) *binaryRelay {
	return newObservedBinaryRelay(t, address, nil)
}

func newObservedBinaryRelay(t *testing.T, address string, observe func(fromAgent bool, e protocol.Envelope)) *binaryRelay {
	r := &binaryRelay{active: map[*websocket.Conn]context.CancelFunc{}}
	target, _ := url.Parse(address)
	httpProxy := httputil.NewSingleHostReverseProxy(target)
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		offline := r.offline
		r.mu.Unlock()
		if offline {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if req.URL.Path != "/api/v1/agent/ws" {
			httpProxy.ServeHTTP(w, req)
			return
		}
		up, resp, err := websocket.Dial(req.Context(), "ws://"+target.Host+req.URL.Path, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": req.Header.Values("Authorization")}})
		if err != nil {
			code := http.StatusBadGateway
			if resp != nil {
				code = resp.StatusCode
			}
			w.WriteHeader(code)
			return
		}
		defer up.CloseNow()
		down, err := websocket.Accept(w, req, nil)
		if err != nil {
			return
		}
		defer down.CloseNow()
		up.SetReadLimit(protocol.MaxMessageBytes)
		down.SetReadLimit(protocol.MaxMessageBytes)
		ctx, cancel := context.WithCancel(req.Context())
		defer cancel()
		r.mu.Lock()
		if r.offline {
			r.mu.Unlock()
			return
		}
		r.active[down] = cancel
		r.mu.Unlock()
		defer func() { r.mu.Lock(); delete(r.active, down); r.mu.Unlock() }()
		read := func(fromAgent bool, data []byte) {
			if observe != nil {
				if e, err := protocol.ParseEnvelope(data); err == nil {
					observe(fromAgent, e)
				}
			}
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer cancel()
			relayFrames(ctx, up, down, func(_ context.Context, raw []byte) { read(false, raw) })
		}()
		relayFrames(ctx, down, up, func(ctx context.Context, raw []byte) {
			read(true, raw)
			r.pause(ctx, raw)
		})
		cancel()
		<-done
	}))
	t.Cleanup(func() { r.block(true); r.Server.Close() })
	return r
}

func (r *binaryRelay) block(blocked bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.offline = blocked
	if blocked {
		for _, cancel := range r.active {
			cancel()
		}
	}
}

func relayFrames(ctx context.Context, from, to *websocket.Conn, pause func(context.Context, []byte)) {
	for {
		kind, data, err := from.Read(ctx)
		if err != nil {
			return
		}
		if pause != nil {
			pause(ctx, data)
		}
		if to.Write(ctx, kind, data) != nil {
			return
		}
	}
}

func (r *binaryRelay) holdResult() <-chan protocol.Envelope {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.held, r.release = make(chan protocol.Envelope, 1), make(chan struct{})
	return r.held
}

func (r *binaryRelay) releaseResult() {
	r.mu.Lock()
	defer r.mu.Unlock()
	close(r.release)
}

func (r *binaryRelay) pause(ctx context.Context, raw []byte) {
	var env protocol.Envelope
	if json.Unmarshal(raw, &env) != nil {
		return
	}
	if env.Type == protocol.TypeInstanceStatus {
		if status, err := protocol.Decode[protocol.InstanceStatus](env); err == nil && !status.Full && len(status.Instances) > 0 {
			r.partial.Add(1)
		}
	}
	if env.Type != protocol.TypeResult {
		return
	}
	r.mu.Lock()
	held, release := r.held, r.release
	r.held = nil
	r.mu.Unlock()
	if held != nil {
		held <- env
		select {
		case <-ctx.Done():
		case <-release:
		}
	}
}
