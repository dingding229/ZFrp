package instance_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin/frptest"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/agent/supervisor"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/frpc"
	"github.com/dingding229/ZFrp/backend/internal/frps"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/id"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

type obj = map[string]any

// panel 是面板侧的真实模块；只有 node 网关、鉴权、审计与隧道来源是假的。
type panel struct {
	servers *frps.Module
	t       *testing.T
	db      *store.DB
	h       http.Handler
	inst    *instance.Module
	gw      *gateway
	tunnels *tunnels
	log     *bytes.Buffer
	audit   *auditLog
}

// auditLog 记录写入的审计动作。
type auditLog struct {
	mu      sync.Mutex
	actions []string
}

func (a *auditLog) Record(_ context.Context, _ store.Querier, e auth.AuditEntry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.actions = append(a.actions, e.Action)
	return nil
}

func (a *auditLog) list() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.actions)
}

func newPanel(t *testing.T, assets instance.AssetResolver) *panel {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "zfrp.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	box, err := secret.NewBox(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	p := &panel{t: t, db: db, gw: newGateway(t, db), tunnels: &tunnels{byClient: map[string][]obj{}}, log: &bytes.Buffer{}, audit: &auditLog{}}
	log := slog.New(slog.NewJSONHandler(&lockedWriter{w: p.log}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	p.inst = instance.New(instance.Deps{Log: log, DB: db, Secrets: box, Bus: events.NewBus(), Audit: p.audit, Nodes: p.gw, Gateway: p.gw})
	fs := frps.New(frps.Deps{Log: log, DB: db, Secrets: box, Audit: p.audit, Nodes: p.gw, Instances: p.inst})
	p.servers = fs
	fc := frpc.New(frpc.Deps{Log: log, DB: db, Audit: p.audit, Nodes: p.gw, Instances: p.inst, Servers: fs})
	p.inst.RegisterRenderer(protocol.KindFRPS, fs)
	p.inst.RegisterRenderer(protocol.KindFRPC, fc)
	p.inst.RegisterAssets(assets)
	fc.RegisterProxies(p.tunnels)
	p.h, err = httpapi.New(httpapi.Options{Log: log, AdminAuth: allow{}, AgentAuth: allow{}, Ready: db.PingContext, Modules: []httpapi.Module{p.inst, fs, fc}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); p.inst.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return p
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(b)
}

type allow struct{}

func (allow) AuthenticateAdmin(*http.Request) (httpapi.Principal, error) {
	return httpapi.Principal{}, nil
}
func (allow) AuthenticateAgent(*http.Request) (httpapi.Principal, error) {
	return httpapi.Principal{}, nil
}

type fixedAsset protocol.Asset

func (a fixedAsset) Resolve(context.Context, string, string, string) (protocol.Asset, error) {
	return protocol.Asset(a), nil
}

type tunnels struct {
	mu       sync.Mutex
	byClient map[string][]obj
}

func (s *tunnels) ProxiesFor(_ context.Context, _ store.Querier, frpcID string) (frpc.Proxies, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out frpc.Proxies
	for _, p := range s.byClient[frpcID] {
		raw, _ := json.Marshal(p)
		out.Proxies = append(out.Proxies, raw)
	}
	return out, nil
}

func (s *tunnels) CountByFrpc(context.Context, store.Querier) (map[string]frpc.TunnelCount, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]frpc.TunnelCount{}
	for id, l := range s.byClient {
		out[id] = frpc.TunnelCount{Tunnels: len(l)}
	}
	return out, nil
}

func (p *panel) setTunnels(frpcID string, list ...obj) {
	p.t.Helper()
	p.tunnels.mu.Lock()
	p.tunnels.byClient[frpcID] = list
	p.tunnels.mu.Unlock()
	err := p.db.Tx(p.t.Context(), func(tx *sql.Tx) error { return p.inst.RequestDeploy(p.t.Context(), tx, frpcID, "tunnel.update") })
	if err != nil {
		p.t.Fatal(err)
	}
}

func (p *panel) call(method, path string, body any, want int) obj {
	p.t.Helper()
	raw, _ := json.Marshal(body)
	rec := httptest.NewRecorder()
	p.h.ServeHTTP(rec, httptest.NewRequest(method, "/api/v1"+path, bytes.NewReader(raw)))
	if rec.Code != want {
		p.t.Fatalf("%s %s 期望 %d，实际 %d：%s", method, path, want, rec.Code, rec.Body)
	}
	var out obj
	json.Unmarshal(rec.Body.Bytes(), &out)
	return out
}

func (p *panel) wantError(method, path string, body any, status int, code string) obj {
	p.t.Helper()
	out := p.call(method, path, body, status)
	if e, _ := out["error"].(obj); e["code"] != code {
		p.t.Fatalf("%s %s 期望错误码 %s，实际 %v", method, path, code, out)
	}
	return out
}

func (p *panel) get(id string) instance.Instance {
	p.t.Helper()
	i, err := p.inst.Lookup(p.t.Context(), p.db, id)
	if err != nil {
		p.t.Fatal(err)
	}
	return i
}

func (p *panel) waitSync(id, status string) {
	p.t.Helper()
	frptest.Eventually(p.t, id+" 变为 "+status, func() bool { return p.get(id).Sync.Status == status })
}

func (p *panel) revisions(id string) (out []string) {
	p.t.Helper()
	list := p.call("GET", "/instances/"+id+"/revisions?page_size=100", nil, 200)
	for _, r := range list["items"].([]any) {
		out = append(out, r.(obj)["status"].(string))
	}
	return out
}

// ---------- 假网关 ----------

// gateway 用真实的 node_commands 表持久化命令，提交后按顺序交给 agent，重连后重发未完成的。
type gateway struct {
	t        *testing.T
	db       *store.DB
	mu       sync.Mutex
	nodes    map[string]*testNode
	handlers map[protocol.Type][]node.MessageHandler
	connect  []node.ConnectHandler
	events   []protocol.Event
	revoked  int
	// intercept 非空时先于 agent 决定命令结果，用于模拟难以按时触发的故障。
	intercept func(t protocol.Type) *protocol.Error
	replay    map[string]any // 按命令 ID 直接返回保存的成功结果，相当于 agent 的命令记录
	hold      func(t protocol.Type, instanceID string) bool
	held      []func() // 已执行但还没有交付的结果
}

// holdResults 扣住符合条件的命令结果，命令保持未结束；状态上报不受影响。
func (g *gateway) holdResults(f func(protocol.Type, string) bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.hold = f
}

// release 交付扣住的结果，返回数量。
func (g *gateway) release() int {
	g.mu.Lock()
	list := g.held
	g.hold, g.held = nil, nil
	g.mu.Unlock()
	for _, f := range list {
		f()
	}
	return len(list)
}

func (g *gateway) heldCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.held)
}

func (g *gateway) RevokeNode(ctx context.Context, q store.Querier, nodeID string) (func(), error) {
	g.mu.Lock()
	g.revoked++
	g.mu.Unlock()
	if _, err := q.ExecContext(ctx, `UPDATE node_credentials SET status = 'revoked' WHERE node_id = ?`, nodeID); err != nil {
		return nil, err
	}
	_, err := q.ExecContext(ctx, `UPDATE node_commands SET status = 'expired' WHERE node_id = ? AND status IN ('pending', 'sent')`, nodeID)
	return func() {}, err
}

func (g *gateway) RecordEvent(_ context.Context, _ string, e protocol.Event) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.events = append(g.events, e)
	return nil
}

func (g *gateway) hasEvent(typ string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, e := range g.events {
		if e.Type == typ {
			return true
		}
	}
	return false
}

func (g *gateway) setIntercept(f func(protocol.Type) *protocol.Error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.intercept = f
}

type testNode struct {
	node.Node
	agent *supervisor.Supervisor
	dir   string
	stop  func()
}

func newGateway(t *testing.T, db *store.DB) *gateway {
	return &gateway{t: t, db: db, nodes: map[string]*testNode{}, handlers: map[protocol.Type][]node.MessageHandler{}}
}

func (g *gateway) Handle(t protocol.Type, h node.MessageHandler) {
	g.handlers[t] = append(g.handlers[t], h)
}
func (g *gateway) OnConnect(h node.ConnectHandler) { g.connect = append(g.connect, h) }
func (g *gateway) Online(id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.nodes[id] != nil && g.nodes[id].Node.Online
}
func (g *gateway) Call(context.Context, string, protocol.Type, any) (protocol.Envelope, error) {
	return protocol.Envelope{}, apierr.NotImplemented("call")
}
func (g *gateway) Get(_ context.Context, id string) (node.Node, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if n := g.nodes[id]; n != nil {
		return n.Node, nil
	}
	return node.Node{}, apierr.NotFound("节点")
}
func (g *gateway) GetInTx(ctx context.Context, _ store.Querier, id string) (node.Node, error) {
	return g.Get(ctx, id)
}

func (g *gateway) List(context.Context) ([]node.Node, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []node.Node
	for _, n := range g.nodes {
		out = append(out, n.Node)
	}
	return out, nil
}

func (g *gateway) Enqueue(ctx context.Context, q store.Querier, nodeID string, t protocol.Type, payload any) (string, error) {
	raw, _ := json.Marshal(payload)
	cmd := id.New(id.Command)
	_, err := q.ExecContext(ctx, `INSERT INTO node_commands (id, node_id, type, payload_enc, status, created_at, expires_at) VALUES (?, ?, ?, ?, 'pending', 0, 0)`,
		cmd, nodeID, t, raw)
	return cmd, err
}

func (g *gateway) add(name, role string) string {
	g.t.Helper()
	nid := id.New(id.Node)
	if _, err := g.db.Exec(`INSERT INTO nodes (id, name, role, created_at, updated_at) VALUES (?, ?, ?, 0, 0)`, nid, name, role); err != nil {
		g.t.Fatal(err)
	}
	g.mu.Lock()
	g.nodes[nid] = &testNode{Node: node.Node{ID: nid, Name: name, Role: role, OS: runtime.GOOS, Arch: runtime.GOARCH,
		Capabilities: []string{"frps", "frpc"}}, dir: g.t.TempDir()}
	g.mu.Unlock()
	return nid
}

func (g *gateway) deliver(t protocol.Type, nodeID, replyTo string, payload any, e *protocol.Error) {
	env, err := protocol.NewEnvelope(id.New("msg"), t, replyTo, payload)
	if err != nil {
		g.t.Error(err)
	}
	env.Error = e
	for _, h := range g.handlers[t] {
		if err := h(context.Background(), nodeID, env); err != nil {
			g.t.Errorf("处理 %s: %v", t, err)
		}
	}
}

// start 启动节点上的 agent 并连上面板。
func (g *gateway) start(nodeID string) {
	g.t.Helper()
	g.mu.Lock()
	n := g.nodes[nodeID]
	g.mu.Unlock()
	changed := make(chan struct{}, 1)
	a, err := supervisor.New(supervisor.Options{Dir: n.dir, Log: slog.New(slog.DiscardHandler), Changed: func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}})
	if err != nil {
		g.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { a.Run(ctx) })
	time.Sleep(50 * time.Millisecond)
	for _, h := range g.connect {
		if err := h(ctx, nodeID, protocol.Hello{Instances: a.Reports()}); err != nil {
			g.t.Fatal(err)
		}
	}
	g.mu.Lock()
	n.agent, n.Node.Online = a, true
	g.mu.Unlock()
	wg.Go(func() { // 上报状态
		for {
			select {
			case <-ctx.Done():
				return
			case <-changed:
				g.deliver(protocol.TypeInstanceStatus, nodeID, "", protocol.InstanceStatus{Instances: a.Reports()}, nil)
			}
		}
	})
	wg.Go(func() { // 逐条执行命令
		for ctx.Err() == nil {
			var cmd, typ string
			var raw []byte
			err := g.db.QueryRow(`SELECT id, type, payload_enc FROM node_commands WHERE node_id = ? AND status = 'pending' ORDER BY rowid LIMIT 1`, nodeID).Scan(&cmd, &typ, &raw)
			if err != nil {
				time.Sleep(20 * time.Millisecond)
				continue
			}
			g.mu.Lock()
			intercept := g.intercept
			saved, replayed := g.replay[cmd]
			g.mu.Unlock()
			var res any
			var e *protocol.Error
			if intercept != nil {
				e = intercept(protocol.Type(typ))
			}
			if replayed {
				res = saved
			} else if e == nil {
				res, e = a.Execute(ctx, cmd, protocol.Type(typ), raw, func(s string) {
					g.deliver(protocol.TypeProgress, nodeID, cmd, protocol.Progress{Stage: s}, nil)
				})
			}
			if ctx.Err() != nil {
				return
			}
			finish := func() {
				g.deliver(protocol.TypeResult, nodeID, cmd, res, e)
				if _, err := g.db.Exec(`UPDATE node_commands SET status = 'succeeded' WHERE id = ?`, cmd); err != nil {
					g.t.Error(err)
				}
			}
			var target struct {
				InstanceID string `json:"instance_id"`
			}
			json.Unmarshal(raw, &target)
			g.mu.Lock()
			held := g.hold != nil && g.hold(protocol.Type(typ), target.InstanceID)
			if held {
				g.held = append(g.held, finish)
			}
			g.mu.Unlock()
			if !held {
				finish()
			} else if _, err := g.db.Exec(`UPDATE node_commands SET status = 'sent' WHERE id = ?`, cmd); err != nil {
				g.t.Error(err)
			}
		}
	})
	g.t.Cleanup(func() { // 失败时附上 frp 日志，便于定位
		if !g.t.Failed() {
			return
		}
		for _, r := range a.Reports() {
			if p, ok := a.LogPath(r.InstanceID); ok {
				raw, _ := os.ReadFile(p)
				g.t.Logf("%s %s 的日志末尾：\n%s", n.Name, r.InstanceID, raw[max(0, len(raw)-3000):])
			}
		}
	})
	n.stop = sync.OnceFunc(func() {
		g.mu.Lock()
		n.Node.Online = false
		g.mu.Unlock()
		cancel()
		wg.Wait()
	})
	g.t.Cleanup(n.stop)
}

func (g *gateway) reports(nodeID string) []protocol.InstanceReport {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.nodes[nodeID].agent.Reports()
}

func (g *gateway) report(nodeID, instanceID string) protocol.InstanceReport {
	for _, r := range g.reports(nodeID) {
		if r.InstanceID == instanceID {
			return r
		}
	}
	return protocol.InstanceReport{}
}

// ---------- 场景 ----------

const fullToken = `集成测试 {{ .Envs.HOME }} "token" \ 0123456789`

type site struct {
	*panel
	server, device string // 节点
	frps, frpc     string
	bind           int
	remote         int
	tunnel         obj
}

func newSite(t *testing.T) *site {
	t.Helper()
	return newSiteWith(t, fixedAsset(frptest.Asset(t)))
}

func newSiteWith(t *testing.T, assets instance.AssetResolver) *site {
	t.Helper()
	p := newPanel(t, assets)
	s := &site{panel: p, server: p.gw.add("公网", "frps"), device: p.gw.add("家里", "frpc"), bind: frptest.Port(t), remote: frptest.Port(t)}
	p.gw.start(s.server)
	p.gw.start(s.device)
	s.frps = p.call("POST", "/frps", obj{"node_id": s.server, "name": "主服务器", "public_host": "127.0.0.1", "bind_addr": "127.0.0.1",
		"bind_port": s.bind, "auth_token": fullToken}, 201)["id"].(string)
	s.frpc = p.call("POST", "/frpc", obj{"node_id": s.device, "frps_id": s.frps}, 201)["id"].(string)
	s.tunnel = proxy("tun_a", frptest.Echo(t, "A"), s.remote)
	p.setTunnels(s.frpc, s.tunnel)
	s.works(s.remote, "A")
	p.waitSync(s.frps, "synced")
	p.waitSync(s.frpc, "synced")
	return s
}

func proxy(name string, local, remote int) obj {
	return obj{"name": name, "type": "tcp", "localIP": "127.0.0.1", "localPort": local, "remotePort": remote}
}

func (s *site) works(port int, want string) {
	s.t.Helper()
	frptest.Eventually(s.t, "隧道可用", func() bool { return frptest.Read(port) == want })
}

func TestDeployMergesChangesAndKeepsFrpcRunning(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	epoch, before := s.gw.report(s.device, s.frpc).Epoch, s.get(s.frpc).LatestRevision
	b, remoteB := frptest.Echo(t, "B"), frptest.Port(t)
	for i := range 5 { // 连续改动合并为一个修订
		s.setTunnels(s.frpc, s.tunnel, proxy(fmt.Sprintf("tun_%d", i), b, remoteB))
	}
	s.works(remoteB, "B")
	s.waitSync(s.frpc, "synced")
	if got := s.get(s.frpc).LatestRevision; got != before+1 {
		t.Errorf("5 次改动应合并为 1 个修订，实际 %d", got-before)
	}
	if s.gw.report(s.device, s.frpc).Epoch != epoch {
		t.Error("仅改隧道时 frpc 被重启")
	}
	// 改名与内容不变的登记都不产生修订。
	s.call("PATCH", "/frpc/"+s.frpc, obj{"name": "新名字"}, 200)
	s.setTunnels(s.frpc, s.tunnel, proxy("tun_4", b, remoteB))
	s.waitSync(s.frpc, "synced")
	if got := s.get(s.frpc); got.LatestRevision != before+1 || got.Name != "新名字" {
		t.Errorf("不应产生新修订: %+v", got)
	}
	// 手动重新下发会产生新修订。
	s.call("POST", "/instances/"+s.frpc+"/redeploy", nil, 202)
	frptest.Eventually(t, "重新下发", func() bool { i := s.get(s.frpc); return i.LatestRevision == before+2 && i.Sync.Status == "synced" })

	detail := s.call("GET", fmt.Sprintf("/instances/%s/revisions/%d", s.frpc, before+1), nil, 200)
	if !strings.Contains(detail["config"].(string), "tun_a") {
		t.Errorf("修订详情缺少配置: %v", detail)
	}
	list := s.call("GET", "/frps", nil, 200)["items"].([]any)[0].(obj)
	if list["frpc_count"] != 1.0 || list["tunnel_count"] != 2.0 || list["instance"].(obj)["state"] != "running" {
		t.Errorf("frps 列表不正确: %v", list)
	}
	for _, out := range []any{list, detail} {
		if raw, _ := json.Marshal(out); bytes.Contains(raw, []byte("0123456789")) {
			t.Error("响应泄露 token")
		}
	}
	if strings.Contains(s.log.String(), "0123456789") {
		t.Error("日志泄露 token")
	}
}

func TestRotateToken(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.call("POST", "/frps/"+s.frps+"/rotate-token", obj{}, 202)
	before := s.get(s.frpc).LatestRevision
	frptest.Eventually(t, "两端都切换到新 token", func() bool {
		a, b := s.get(s.frps), s.get(s.frpc)
		return a.Sync.Status == "synced" && b.Sync.Status == "synced" && a.LatestRevision == 2 && b.LatestRevision == before+1
	})
	s.works(s.remote, "A")
	for _, st := range append(s.revisions(s.frps), s.revisions(s.frpc)...) {
		if st != "applied" {
			t.Fatalf("更换 token 过程中不应有失败的修订: %s", st)
		}
	}
	// frps 停止期间更换：frpc 必须等它重新运行，否则会回滚到旧 token。
	s.call("POST", "/instances/"+s.frps+"/control", obj{"action": "stop"}, 202)
	frptest.Eventually(t, "frps 停止", func() bool { return s.get(s.frps).ActualState == "stopped" })
	s.call("POST", "/frps/"+s.frps+"/rotate-token", obj{}, 202)
	frptest.Eventually(t, "frpc 等待 frps", func() bool { return strings.Contains(s.get(s.frpc).Sync.Error, "主服务器") })
	s.call("POST", "/instances/"+s.frps+"/control", obj{"action": "start"}, 202)
	s.waitSync(s.frpc, "synced")
	s.works(s.remote, "A")
}

func TestFailedDeployIsReportedAndRecoverable(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	s.call("PATCH", "/frps/"+s.frps, obj{"bind_port": busy.Addr().(*net.TCPAddr).Port}, 200)
	s.waitSync(s.frps, "failed")
	if i := s.get(s.frps); i.AppliedRevision != 1 || i.LatestRevision != 2 || !strings.Contains(i.Sync.Error, "in use") {
		t.Fatalf("失败原因不正确: %+v", i)
	}
	if got := s.revisions(s.frps); got[0] != "rolled_back" || got[1] != "applied" {
		t.Fatalf("修订状态: %v", got)
	}
	s.works(s.remote, "A") // frps 已恢复，frpc 没有被带着切换
	time.Sleep(time.Second)
	if got := s.get(s.frps).LatestRevision; got != 2 {
		t.Fatal("失败后不应自动重试")
	}
	s.call("PATCH", "/frps/"+s.frps, obj{"bind_port": s.bind}, 200)
	s.waitSync(s.frps, "synced")
	s.waitSync(s.frpc, "synced")
	s.works(s.remote, "A")
}

func TestOfflineChangesAndReconcile(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	before := s.get(s.frpc).LatestRevision
	s.gw.nodes[s.device].stop()
	b := frptest.Echo(t, "B")
	var last int
	for i := range 3 { // 每次间隔超过合并窗口，仍只应下发最后一次
		last = frptest.Port(t)
		s.setTunnels(s.frpc, s.tunnel, proxy(fmt.Sprintf("tun_%d", i), b, last))
		time.Sleep(400 * time.Millisecond)
	}
	out := s.call("GET", "/instances/"+s.frpc, nil, 200)
	if out["state"] != "unknown" || out["sync"].(obj)["status"] != "pending" {
		t.Fatalf("离线时的状态不正确: %v", out)
	}
	s.wantError("POST", "/instances/"+s.frpc+"/control", obj{"action": "restart"}, 409, "node_offline")
	s.gw.start(s.device)
	s.works(last, "B")
	s.waitSync(s.frpc, "synced")
	if got := s.get(s.frpc).LatestRevision; got != before+1 {
		t.Fatalf("离线期间的改动应只下发最新一次，实际 %d 个", got-before)
	}

	// 离线时停止，重连后执行。
	s.gw.nodes[s.device].stop()
	s.call("POST", "/instances/"+s.frpc+"/control", obj{"action": "stop"}, 202)
	s.gw.start(s.device)
	frptest.Eventually(t, "重连后停止", func() bool { return s.get(s.frpc).ActualState == "stopped" })
	s.call("POST", "/instances/"+s.frpc+"/control", obj{"action": "start"}, 202)
	s.works(last, "B")

	// 面板恢复到旧备份：修订号偏小，应从 agent 见过的最大值之后继续。
	s.gw.nodes[s.device].stop()
	if _, err := s.db.Exec(`DELETE FROM config_revisions WHERE instance_id = ?`, s.frpc); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE instances SET latest_revision = 0, applied_revision = 0, latest_seq = 0 WHERE id = ?`, s.frpc); err != nil {
		t.Fatal(err)
	}
	s.gw.start(s.device)
	frptest.Eventually(t, "修订号续上", func() bool { i := s.get(s.frpc); return i.Sync.Status == "synced" && i.LatestRevision == before+2 })

	// agent 数据丢失：重新下发。
	s.gw.nodes[s.device].stop()
	s.gw.nodes[s.device].dir = t.TempDir()
	s.gw.start(s.device)
	frptest.Eventually(t, "重新下发到空 agent", func() bool { i := s.get(s.frpc); return i.Sync.Status == "synced" && i.LatestRevision == before+3 })
	s.works(last, "B")

	// 备份之后删除过的实例：agent 上只剩墓碑，面板应提高序号与修订号后重新下发。
	seq := s.gw.report(s.device, s.frpc).HighestSeq + 100
	raw, _ := json.Marshal(protocol.InstanceRemove{InstanceID: s.frpc, Seq: seq})
	if _, e := s.gw.nodes[s.device].agent.Execute(t.Context(), "cmd_elsewhere", protocol.TypeInstanceRemove, raw, nil); e != nil {
		t.Fatal(e)
	}
	s.gw.nodes[s.device].stop()
	s.gw.start(s.device)
	frptest.Eventually(t, "越过墓碑重新下发", func() bool {
		return s.get(s.frpc).Sync.Status == "synced" && s.gw.report(s.device, s.frpc).HighestSeq > seq
	})
	s.works(last, "B")
}

// 面板没有记录的实例只登记，管理员确认后才移除。
func TestOrphanIsKeptUntilConfirmed(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	path := "/nodes/" + s.device + "/orphans"
	list := func() []any { return s.call("GET", path, nil, 200)["items"].([]any) }
	if len(list()) != 0 {
		t.Fatal("不应有未记录的实例")
	}
	s.gw.nodes[s.device].stop()
	if _, err := s.db.Exec(`DELETE FROM instances WHERE id = ?`, s.frpc); err != nil {
		t.Fatal(err)
	}
	s.gw.start(s.device)
	frptest.Eventually(t, "登记", func() bool { l := list(); return len(l) == 1 && l[0].(obj)["state"] == "running" })
	if o := list()[0].(obj); o["instance_id"] != s.frpc || o["kind"] != "frpc" || o["removing"] != false || o["version"] == "" {
		t.Fatalf("内容不正确: %v", o)
	}
	if !s.gw.hasEvent("instance.orphan_found") {
		t.Error("没有产生警告事件")
	}
	s.works(s.remote, "A") // 继续运行
	s.wantError("DELETE", path+"/ins_x", nil, 404, "not_found")
	s.wantError("GET", "/nodes/nod_x/orphans", nil, 404, "not_found")

	s.gw.nodes[s.device].stop() // 离线时确认，重连后执行
	s.call("DELETE", path+"/"+s.frpc, nil, 202)
	s.call("DELETE", path+"/"+s.frpc, nil, 202)
	if o := list()[0].(obj); o["removing"] != true || o["state"] != "unknown" {
		t.Fatalf("应等待移除: %v", o)
	}
	// 登记的序号偏旧时，以 agent 返回的最大值重新下发。
	if _, err := s.db.Exec(`UPDATE node_commands SET payload_enc = ? WHERE status = 'pending'`,
		[]byte(fmt.Sprintf(`{"instance_id":%q,"seq":1}`, s.frpc))); err != nil {
		t.Fatal(err)
	}
	s.gw.start(s.device)
	frptest.Eventually(t, "移除", func() bool { return len(list()) == 0 })
	if r := s.gw.report(s.device, s.frpc); r.InstanceID != "" {
		t.Fatalf("agent 仍有该实例: %+v", r)
	}
	if frptest.Read(s.remote) != "" {
		t.Fatal("frpc 仍在运行")
	}
}

// 恢复旧备份后，备份中未结束的命令会重发，agent 返回当年保存的结果。
func TestReplayedResultAfterRestore(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	old, oldReport := s.get(s.frpc), s.gw.report(s.device, s.frpc)
	var cmd string
	if err := s.db.QueryRow(`SELECT command_id FROM config_revisions WHERE instance_id = ? AND revision = ?`, s.frpc, old.LatestRevision).Scan(&cmd); err != nil {
		t.Fatal(err)
	}
	b, remoteB := frptest.Echo(t, "B"), frptest.Port(t)
	s.setTunnels(s.frpc, s.tunnel, proxy("tun_b", b, remoteB))
	s.works(remoteB, "B")
	s.waitSync(s.frpc, "synced")
	newer := s.gw.report(s.device, s.frpc)

	s.gw.nodes[s.device].stop()
	for _, q := range []string{
		fmt.Sprintf(`DELETE FROM config_revisions WHERE instance_id = '%s' AND revision > %d`, s.frpc, old.LatestRevision),
		fmt.Sprintf(`UPDATE config_revisions SET status = 'pending' WHERE instance_id = '%s' AND revision = %d`, s.frpc, old.LatestRevision),
		fmt.Sprintf(`UPDATE instances SET latest_revision = %d, applied_revision = 0, latest_seq = %d WHERE id = '%s'`, old.LatestRevision, oldReport.HighestSeq, s.frpc),
		fmt.Sprintf(`UPDATE node_commands SET status = 'pending' WHERE id = '%s'`, cmd),
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	s.gw.mu.Lock()
	s.gw.replay = map[string]any{cmd: protocol.ApplyResult{Report: oldReport, Method: "reload"}}
	s.gw.mu.Unlock()
	s.gw.start(s.device)
	frptest.Eventually(t, "以更大的序号与修订号重新下发", func() bool {
		i, rep := s.get(s.frpc), s.gw.report(s.device, s.frpc)
		return i.Sync.Status == "synced" && i.AppliedRevision > newer.HighestRevision && rep.AppliedRevision == i.AppliedRevision && rep.HighestSeq > newer.HighestSeq
	})
	s.works(remoteB, "B")

	// 重放的旧结果不改写当前状态。
	before := s.get(s.frpc)
	oldReport.State = protocol.StateFailed
	s.gw.deliver(protocol.TypeResult, s.device, cmd, protocol.ApplyResult{Report: oldReport}, nil)
	s.gw.deliver(protocol.TypeResult, s.device, "cmd_old_restart", oldReport, nil)
	if now := s.get(s.frpc); now.AppliedRevision != before.AppliedRevision || now.ActualState != "running" || now.Sync.Status != "synced" {
		t.Fatalf("旧结果覆盖了当前状态: %+v", now)
	}

	// 启停命令返回 stale_revision 时，同时提高序号与修订号，再重新下发。
	rep := s.gw.report(s.device, s.frpc)
	rep.HighestSeq, rep.HighestRevision = rep.HighestSeq+50, rep.HighestRevision+5
	s.gw.deliver(protocol.TypeResult, s.device, "cmd_stale", rep, &protocol.Error{Code: protocol.ErrStaleRevision, Message: "过旧"})
	frptest.Eventually(t, "从 agent 的最大值之后继续", func() bool {
		now := s.gw.report(s.device, s.frpc)
		return s.get(s.frpc).Sync.Status == "synced" && now.HighestSeq > rep.HighestSeq && now.AppliedRevision == rep.HighestRevision+1
	})
}

func TestInterruptedIsRetriedOnce(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	var left atomic.Int64
	s.gw.setIntercept(func(typ protocol.Type) *protocol.Error {
		if typ == protocol.TypeInstanceApply && left.Add(-1) >= 0 {
			return &protocol.Error{Code: protocol.ErrInterrupted, Message: "模拟中断"}
		}
		return nil
	})
	before := s.get(s.frpc).LatestRevision
	redeploy := func() { s.call("POST", "/instances/"+s.frpc+"/redeploy", nil, 202) }
	left.Store(1)
	redeploy()
	frptest.Eventually(t, "自动重试成功", func() bool { i := s.get(s.frpc); return i.LatestRevision == before+2 && i.Sync.Status == "synced" })
	if got := s.revisions(s.frpc); got[0] != "applied" || got[1] != "failed" {
		t.Fatalf("修订状态: %v", got)
	}
	left.Store(100)
	redeploy()
	frptest.Eventually(t, "重试一次后保持失败", func() bool { i := s.get(s.frpc); return i.LatestRevision == before+4 && i.Sync.Status == "failed" })
	time.Sleep(time.Second)
	if got := s.get(s.frpc).LatestRevision; got != before+4 {
		t.Fatalf("只应自动重试一次，实际又产生 %d 个修订", got-before-4)
	}
	s.works(s.remote, "A")
}

func TestDelete(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.wantError("DELETE", "/frps/"+s.frps, nil, 409, "frps_in_use")
	s.wantError("DELETE", "/frpc/"+s.frpc, nil, 409, "frpc_in_use")
	s.tunnels.mu.Lock()
	delete(s.tunnels.byClient, s.frpc)
	s.tunnels.mu.Unlock()
	s.call("DELETE", "/frpc/"+s.frpc, nil, 202)
	frptest.Eventually(t, "frpc 删除", func() bool { return len(s.call("GET", "/frpc", nil, 200)["items"].([]any)) == 0 })
	if r := s.gw.report(s.device, s.frpc); r.InstanceID != "" {
		t.Fatalf("agent 仍有该实例: %+v", r)
	}
	s.gw.nodes[s.server].stop() // 离线时删除，重连后完成
	s.call("DELETE", "/frps/"+s.frps, nil, 202)
	if out := s.call("GET", "/frps/"+s.frps, nil, 200); out["instance"].(obj)["deleting"] != true {
		t.Fatalf("应显示为正在删除: %v", out)
	}
	s.wantError("PATCH", "/frps/"+s.frps, obj{"bind_port": 1234}, 409, "deleting")
	s.gw.start(s.server)
	frptest.Eventually(t, "frps 删除", func() bool { return len(s.call("GET", "/instances", nil, 200)["items"].([]any)) == 0 })
}

// 每个选项都写入后仍能通过官方 verify 并启动。
func TestEveryOptionIsAcceptedByFrp(t *testing.T) {
	t.Parallel()
	p := newPanel(t, fixedAsset(frptest.Asset(t)))
	n := p.gw.add("混合", "hybrid")
	p.gw.start(n)
	port := func() int { return frptest.Port(t) }
	bind := port()
	options := func(tlsForce bool) obj {
		return obj{"proxy_bind_addr": "127.0.0.1", "vhost_http_timeout": 30, "tcpmux_passthrough": true, "max_ports_per_client": 5,
			"user_conn_timeout": 5, "udp_packet_size": 1400, "detailed_errors_to_client": false, "log_level": "debug", "log_max_days": 7,
			"transport": obj{"tcp_mux": false, "max_pool_count": 3, "heartbeat_timeout": 60, "tls_force": tlsForce}}
	}
	fs := p.call("POST", "/frps", obj{"node_id": n, "name": "全部选项", "public_host": "localhost", "bind_addr": "127.0.0.1", "bind_port": bind,
		"kcp_bind_port": port(), "quic_bind_port": port(), "vhost_http_port": port(), "vhost_https_port": port(), "tcpmux_connect_port": port(),
		"subdomain_host": "T.example.com", "allow_ports": []obj{{"start": 30000, "end": 30100}, {"start": 20000, "end": 20000}},
		"options": options(true)}, 201)
	id := fs["id"].(string)
	p.waitSync(id, "synced")
	if fs["subdomain_host"] != "t.example.com" || fs["allow_ports"].([]any)[0].(obj)["start"] != 20000.0 {
		t.Errorf("保存的内容不正确: %v", fs)
	}
	connect := func(proto, addr string) {
		t.Helper()
		dev := p.gw.add("设备 "+proto, "frpc")
		p.gw.start(dev)
		c := p.call("POST", "/frpc", obj{"node_id": dev, "frps_id": id, "transport_protocol": proto, "options": obj{
			"server_addr_override": addr, "nat_hole_stun_server": "stun.example.com:3478", "dns_server": "127.0.0.11",
			"log_level": "warn", "log_max_days": 2,
			"transport": obj{"pool_count": 2, "dial_server_timeout": 5, "heartbeat_interval": 10, "heartbeat_timeout": 30}}}, 201)["id"].(string)
		remote := 30000 + len(proto) + int(proto[0])%50
		p.setTunnels(c, proxy("tun_"+proto, frptest.Echo(t, proto), remote))
		frptest.Eventually(t, proto+" 隧道可用", func() bool { return frptest.Read(remote) == proto })
	}
	for _, proto := range []string{"tcp", "kcp", "quic", "websocket"} {
		connect(proto, "127.0.0.1")
	}
	// frps 不处理 wss 的 TLS，需要由前面的 HTTPS 反向代理终止，且不能同时要求 TLS。
	dev := p.gw.add("wss 设备", "frpc")
	p.wantError("POST", "/frpc", obj{"node_id": dev, "frps_id": id, "transport_protocol": "wss"}, 422, "validation_failed")
	p.call("PATCH", "/frps/"+id, obj{"options": options(false)}, 200)
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.2:%d", bind))
	if err != nil {
		t.Fatal(err)
	}
	edge := httptest.NewUnstartedServer(httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", bind)}))
	edge.Listener.Close()
	edge.Listener = ln
	edge.StartTLS()
	t.Cleanup(edge.CloseClientConnections) // 先断开长连接；监听随测试进程结束
	p.waitSync(id, "synced")
	connect("wss", "127.0.0.2")
	p.wantError("PATCH", "/frps/"+id, obj{"options": options(true)}, 409, "clients_affected")
	// 正在被 kcp 使用的端口不能关闭。
	p.wantError("PATCH", "/frps/"+id, obj{"kcp_bind_port": nil}, 409, "clients_affected")
}

func TestInputValidation(t *testing.T) {
	t.Parallel()
	p := newPanel(t, notImplemented{})
	server, device := p.gw.add("服务器", "frps"), p.gw.add("设备", "frpc")
	base := func(change obj) obj {
		out := obj{"node_id": server, "name": "a", "public_host": "frp.example.com", "bind_port": 7000}
		for k, v := range change {
			out[k] = v
		}
		return out
	}
	id := p.call("POST", "/frps", base(obj{"vhost_http_port": 7000, "vhost_https_port": 7000}), 201)["id"].(string)
	for name, c := range map[string]struct {
		change obj
		status int
		code   string
	}{
		"节点不存在":     {obj{"node_id": "nod_x"}, 422, "validation_failed"},
		"节点用途不符":    {obj{"node_id": device}, 422, "validation_failed"},
		"缺少端口":      {obj{"bind_port": nil}, 422, "validation_failed"},
		"端口越界":      {obj{"bind_port": 70000}, 422, "validation_failed"},
		"地址带协议":     {obj{"public_host": "https://a.com"}, 422, "validation_failed"},
		"名称含换行":     {obj{"name": "a\nb"}, 422, "validation_failed"},
		"token 过短":  {obj{"auth_token": "short"}, 422, "validation_failed"},
		"token 含换行": {obj{"auth_token": "0123456789\n0123456789"}, 422, "validation_failed"},
		"范围重叠":      {obj{"allow_ports": []obj{{"start": 1, "end": 10}, {"start": 10, "end": 20}}}, 422, "validation_failed"},
		"未知选项":      {obj{"options": obj{"x": 1}}, 400, "bad_request"},
		"未知字段":      {obj{"x": 1}, 400, "bad_request"},
		"版本号无效":     {obj{"bind_port": 7001, "name": "b", "frp_version": "../1"}, 422, "validation_failed"},
		"同节点端口冲突":   {obj{"name": "b"}, 409, "port_conflict"},
		"自身端口冲突":    {obj{"name": "b", "bind_port": 7001, "tcpmux_connect_port": 7001}, 409, "port_conflict"},
		"UDP 端口冲突":  {obj{"name": "b", "bind_port": 7001, "kcp_bind_port": 7001, "quic_bind_port": 7001}, 409, "port_conflict"},
		"同节点重名":     {obj{"bind_port": 7001}, 409, "name_conflict"},
	} {
		t.Run(name, func(t *testing.T) {
			q := *p
			q.t = t
			q.wantError("POST", "/frps", base(c.change), c.status, c.code)
		})
	}
	// TCP 与 UDP 可以使用相同端口号。
	p.call("POST", "/frps", base(obj{"name": "b", "bind_port": 7001, "kcp_bind_port": 7001, "options": obj{"proxy_bind_addr": "127.0.0.1"}}), 201)
	list, err := p.servers.ListByNode(t.Context(), p.db, server)
	if err != nil || len(list) != 2 {
		t.Fatalf("应返回该节点的 2 台 frps: %+v %v", list, err)
	}
	a, b := list[0], list[1]
	if a.ID != id || a.NodeID != server || a.Name != "a" || a.BindAddr != "0.0.0.0" || a.ProxyBindAddr != "0.0.0.0" ||
		b.Name != "b" || b.BindAddr != "0.0.0.0" || b.ProxyBindAddr != "127.0.0.1" {
		t.Fatalf("内容不正确: %+v", list)
	}
	if list, err := p.servers.ListByNode(t.Context(), p.db, device); err != nil || len(list) != 0 {
		t.Fatalf("其他节点不应有 frps: %+v %v", list, err)
	}
	p.wantError("PATCH", "/frps/"+id, obj{}, 400, "bad_request")

	c := p.call("POST", "/frpc", obj{"node_id": device, "frps_id": id}, 201)
	if c["name"] != "a" || c["frps_name"] != "a" || c["transport_protocol"] != "tcp" {
		t.Errorf("默认值不正确: %v", c)
	}
	p.wantError("POST", "/frpc", obj{"node_id": device, "frps_id": id}, 409, "already_connected")
	p.wantError("POST", "/frpc", obj{"node_id": device, "frps_id": "ins_x"}, 422, "validation_failed")
	p.wantError("PATCH", "/frpc/"+c["id"].(string), obj{"transport_protocol": "quic"}, 422, "validation_failed")
	p.wantError("PATCH", "/frpc/"+c["id"].(string), obj{"options": obj{"transport": obj{"heartbeat_interval": 30, "heartbeat_timeout": 10}}}, 422, "validation_failed")
	p.wantError("GET", "/instances/ins_x", nil, 404, "not_found")
}

type notImplemented struct{}

func (notImplemented) Resolve(context.Context, string, string, string) (protocol.Asset, error) {
	return protocol.Asset{}, apierr.NotImplemented("release.resolve")
}

func TestReservedPorts(t *testing.T) {
	got := frps.Server{BindPort: 1, KCPBindPort: 2, VhostHTTPPort: 1}.ReservedPorts()
	want := []frps.ReservedPort{{Protocol: "tcp", Port: 1, Name: "bind_port"}, {Protocol: "udp", Port: 2, Name: "kcp_bind_port"}, {Protocol: "tcp", Port: 1, Name: "vhost_http_port"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("%v", got)
	}
}
