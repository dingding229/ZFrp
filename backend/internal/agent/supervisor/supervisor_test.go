package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin/frptest"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

const token = "测试 token {{ .Envs.HOME }} \"'\\ 0123456789"

var testTiming = timing{poll: 100 * time.Millisecond, ready: 10 * time.Second, stable: 300 * time.Millisecond,
	login: 4 * time.Second, verify: 10 * time.Second, backoff: 100 * time.Millisecond}

type agentUnderTest struct {
	*Supervisor
	t      testing.TB
	seq    int
	mu     sync.Mutex
	events []protocol.Event
	stop   func()
}

// startAgent 在 dir 上启动一个 supervisor，返回时 Run 已在后台执行。
func startAgent(t testing.TB, dir string) *agentUnderTest {
	t.Helper()
	a := &agentUnderTest{t: t}
	s, err := New(Options{Dir: dir, Log: slog.New(slog.DiscardHandler), Emit: func(e protocol.Event) {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.events = append(a.events, e)
	}})
	if err != nil {
		t.Fatal(err)
	}
	s.time, a.Supervisor = testTiming, s
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	a.stop = sync.OnceFunc(func() { cancel(); <-done })
	t.Cleanup(a.stop)
	frptest.Eventually(t, "supervisor 启动", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.runCtx != nil })
	return a
}

func (a *agentUnderTest) hasEvent(typ string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, e := range a.events {
		if e.Type == typ {
			return true
		}
	}
	return false
}

func (a *agentUnderTest) exec(id string, typ protocol.Type, payload any) (json.RawMessage, *protocol.Error) {
	a.t.Helper()
	raw, _ := json.Marshal(payload)
	res, e := a.Execute(context.Background(), id, typ, raw, nil)
	out, _ := json.Marshal(res)
	return out, e
}

func (a *agentUnderTest) apply(c protocol.InstanceApply) (protocol.ApplyResult, *protocol.Error) {
	a.t.Helper()
	a.seq++
	raw, e := a.exec(fmt.Sprintf("cmd_%s_%d", c.InstanceID, a.seq), protocol.TypeInstanceApply, c)
	var r protocol.ApplyResult
	json.Unmarshal(raw, &r)
	return r, e
}

func (a *agentUnderTest) mustApply(c protocol.InstanceApply) protocol.ApplyResult {
	a.t.Helper()
	r, e := a.apply(c)
	if e != nil {
		a.t.Fatalf("下发 %s 修订 %d: %v", c.InstanceID, c.Revision, e)
	}
	return r
}

func (a *agentUnderTest) pid(id string) int {
	a.t.Helper()
	a.Supervisor.mu.Lock()
	i := a.instances[id]
	a.Supervisor.mu.Unlock()
	if i == nil {
		a.t.Fatalf("实例 %s 不存在", id)
	}
	i.op.Lock()
	defer i.op.Unlock()
	if i.proc == nil {
		return 0
	}
	return i.proc.pid
}

func (a *agentUnderTest) report(id string) protocol.InstanceReport {
	for _, r := range a.Reports() {
		if r.InstanceID == id {
			return r
		}
	}
	return protocol.InstanceReport{}
}

type obj = map[string]any

func command(id string, kind protocol.Kind, rev int64, asset protocol.Asset, cfg obj) protocol.InstanceApply {
	raw, _ := json.Marshal(cfg)
	return protocol.InstanceApply{InstanceID: id, Kind: kind, Revision: rev, DesiredState: protocol.DesiredRunning, Asset: asset,
		Config: string(raw), AuthToken: token, Digest: protocol.ConfigDigest(kind, asset.Version, string(raw), token)}
}

func tcpProxy(name string, local, remote int) obj {
	return obj{"name": name, "type": "tcp", "localIP": "127.0.0.1", "localPort": local, "remotePort": remote}
}

// lab 是一台 frps 加一台 frpc，已有一条可用的隧道 tun_a。
type lab struct {
	*agentUnderTest
	asset      protocol.Asset
	bind       int
	localA     int
	remoteA    int
	frpc, frps func(rev int64, change func(obj)) protocol.InstanceApply
}

func newLab(t *testing.T) *lab {
	t.Helper()
	l := &lab{asset: frptest.Asset(t), bind: frptest.Port(t), localA: frptest.Echo(t, "A"), remoteA: frptest.Port(t)}
	l.agentUnderTest = startAgent(t, t.TempDir())
	build := func(id string, kind protocol.Kind, base func() obj) func(int64, func(obj)) protocol.InstanceApply {
		return func(rev int64, change func(obj)) protocol.InstanceApply {
			cfg := base()
			if change != nil {
				change(cfg)
			}
			return command(id, kind, rev, l.asset, cfg)
		}
	}
	l.frps = build("ins_s", protocol.KindFRPS, func() obj { return obj{"bindAddr": "127.0.0.1", "bindPort": l.bind} })
	l.frpc = build("ins_c", protocol.KindFRPC, func() obj {
		return obj{"serverAddr": "127.0.0.1", "serverPort": l.bind, "proxies": []any{tcpProxy("tun_a", l.localA, l.remoteA)}}
	})
	if r := l.mustApply(l.frps(1, nil)); r.Method != "install" || r.Report.State != protocol.StateRunning {
		t.Fatalf("frps 首次下发: %+v", r)
	}
	l.mustApply(l.frpc(1, nil))
	l.tunnelWorks("A", l.remoteA)
	return l
}

func (l *lab) tunnelWorks(want string, port int) {
	l.t.Helper()
	frptest.Eventually(l.t, "隧道可用", func() bool { return frptest.Read(port) == want })
}

func wantCode(t testing.TB, e *protocol.Error, code protocol.ErrorCode) {
	t.Helper()
	if e == nil || e.Code != code {
		t.Fatalf("期望错误 %s，实际 %v", code, e)
	}
	if strings.Contains(e.Message, token) {
		t.Fatal("错误信息泄露 token")
	}
}

func TestTunnelChangeKeepsProcess(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	pid := l.pid("ins_c")
	b, remoteB := frptest.Echo(t, "B"), frptest.Port(t)
	add := func(c obj) { c["proxies"] = append(c["proxies"].([]any), tcpProxy("tun_b", b, remoteB)) }
	if r := l.mustApply(l.frpc(2, add)); r.Method != "reload" || r.Report.AppliedRevision != 2 {
		t.Fatalf("应使用 reload: %+v", r)
	}
	l.tunnelWorks("B", remoteB)
	l.tunnelWorks("A", l.remoteA)
	if got := l.pid("ins_c"); got != pid {
		t.Fatalf("仅改隧道时进程号变化: %d -> %d", pid, got)
	}
	// 端口被 frps 拒绝时只影响该隧道。
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	l.mustApply(l.frpc(3, func(c obj) {
		add(c)
		c["proxies"] = append(c["proxies"].([]any), tcpProxy("tun_bad", b, occupied.Addr().(*net.TCPAddr).Port))
	}))
	frptest.Eventually(t, "单条隧道报告错误", func() bool {
		st := map[string]string{}
		for _, p := range l.report("ins_c").Proxies {
			st[p.Name] = p.Status
		}
		return st["tun_bad"] == "start error" && st["tun_a"] == "running" && st["tun_b"] == "running"
	})
	// 公共字段变化必须重启。
	if r := l.mustApply(l.frpc(4, func(c obj) { c["transport"] = obj{"poolCount": 2} })); r.Method != "restart" {
		t.Fatalf("应重启: %+v", r)
	}
	if l.pid("ins_c") == pid {
		t.Fatal("公共字段变化后进程没有重启")
	}
	l.tunnelWorks("A", l.remoteA)
}

func TestInvalidConfigDoesNotTouchProcess(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	pid := l.pid("ins_c")
	for n, change := range []func(obj){
		func(c obj) { c["unknownField"] = 1 },
		func(c obj) { c["proxies"] = []any{obj{"name": "x", "type": "不存在", "secretKey": "s"}} },
	} {
		rev := int64(n + 2)
		r, e := l.apply(l.frpc(rev, change))
		wantCode(t, e, protocol.ErrConfigInvalid)
		if r.Report.AppliedRevision != 1 || r.Report.HighestRevision != rev {
			t.Fatalf("修订号不正确: %+v", r.Report)
		}
	}
	if l.pid("ins_c") != pid || frptest.Read(l.remoteA) != "A" {
		t.Fatal("校验失败影响了运行中的进程")
	}
}

func TestFailedSwitchRollsBack(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	r, e := l.apply(l.frps(2, func(c obj) { c["bindPort"] = busy.Addr().(*net.TCPAddr).Port }))
	wantCode(t, e, protocol.ErrRolledBack)
	if r.Report.AppliedRevision != 1 || r.Report.State != protocol.StateRunning || !strings.Contains(e.Message, "in use") {
		t.Fatalf("frps 未恢复: %+v %v", r, e)
	}
	l.tunnelWorks("A", l.remoteA)

	r, e = l.apply(l.frpc(2, func(c obj) { c["serverPort"] = frptest.Port(t) }))
	wantCode(t, e, protocol.ErrRolledBack)
	if r.Report.AppliedRevision != 1 {
		t.Fatalf("frpc 未恢复: %+v", r)
	}
	l.tunnelWorks("A", l.remoteA)

	// 之后仍能正常下发。
	l.mustApply(l.frpc(3, func(c obj) { c["transport"] = obj{"poolCount": 2} }))
	l.tunnelWorks("A", l.remoteA)
	if !l.hasEvent("config.rolled_back") {
		t.Fatal("没有上报回滚事件")
	}
}

func TestServerDownDoesNotRollBack(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	if _, e := l.exec("cmd_stop", protocol.TypeInstanceControl, protocol.InstanceControl{InstanceID: "ins_s", Action: protocol.ActionStop}); e != nil {
		t.Fatal(e)
	}
	b, remoteB := frptest.Echo(t, "B"), frptest.Port(t)
	l.mustApply(l.frpc(2, func(c obj) {
		c["log"] = obj{"level": "debug"} // 需要重启，但连接方式没变
		c["proxies"] = []any{tcpProxy("tun_b", b, remoteB)}
	}))
	if _, e := l.exec("cmd_start", protocol.TypeInstanceControl, protocol.InstanceControl{InstanceID: "ins_s", Action: protocol.ActionStart}); e != nil {
		t.Fatal(e)
	}
	l.tunnelWorks("B", remoteB)
}

func TestFirstInstallFailure(t *testing.T) {
	t.Parallel()
	asset := frptest.Asset(t)
	a := startAgent(t, t.TempDir())
	bad := asset
	bad.SHA256 = strings.Repeat("0", 64)
	c := command("ins_s", protocol.KindFRPS, 1, bad, obj{"bindAddr": "127.0.0.1", "bindPort": frptest.Port(t)})
	_, e := a.apply(c)
	wantCode(t, e, protocol.ErrChecksumMismatch)
	if left, _ := filepath.Glob(filepath.Join(a.Dir, "versions", "*")); len(left) != 0 || a.pid("ins_s") != 0 {
		t.Fatalf("校验不符仍留下文件或启动了进程: %v", left)
	}

	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	port := busy.Addr().(*net.TCPAddr).Port
	r, e := a.apply(command("ins_s", protocol.KindFRPS, 2, asset, obj{"bindAddr": "127.0.0.1", "bindPort": port}))
	wantCode(t, e, protocol.ErrRolledBack)
	if r.Report.AppliedRevision != 0 || r.Report.State != protocol.StateFailed || a.pid("ins_s") != 0 {
		t.Fatalf("首次失败后状态不正确: %+v", r)
	}
	busy.Close()
	if r := a.mustApply(command("ins_s", protocol.KindFRPS, 3, asset, obj{"bindAddr": "127.0.0.1", "bindPort": port})); r.Report.State != protocol.StateRunning {
		t.Fatalf("修正后应能启动: %+v", r)
	}
}

func TestCommandIdempotency(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	pid := l.pid("ins_c")
	c := l.frpc(2, func(c obj) { c["transport"] = obj{"poolCount": 3} })
	raw, _ := json.Marshal(c)
	if _, e := l.Execute(t.Context(), "cmd_same", protocol.TypeInstanceApply, raw, nil); e != nil {
		t.Fatal(e)
	}
	after := l.pid("ins_c")
	if _, e := l.Execute(t.Context(), "cmd_same", protocol.TypeInstanceApply, raw, nil); e != nil || l.pid("ins_c") != after || after == pid {
		t.Fatalf("重复命令应返回相同结果且不重新执行: %v", e)
	}
	if _, e := l.apply(c); e != nil {
		t.Fatalf("修订与摘要都相同应直接成功: %v", e)
	}
	r, e := l.apply(l.frpc(1, nil))
	wantCode(t, e, protocol.ErrStaleRevision)
	if r.Report.HighestRevision != 2 {
		t.Fatalf("应附带已见过的最大修订号: %+v", r.Report)
	}
	c = l.frpc(3, nil)
	c.Config += " "
	_, e = l.apply(c)
	wantCode(t, e, protocol.ErrDigestMismatch)
	// 相同内容的新修订只更新编号。
	pid = l.pid("ins_s")
	if r := l.mustApply(l.frps(5, nil)); r.Method != "none" || r.Report.AppliedRevision != 5 || l.pid("ins_s") != pid {
		t.Fatalf("内容未变不应重启: %+v", r)
	}
}

func TestSpecialCharactersReachFrpUnchanged(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	const nasty = "{{ .Envs.HOME }} \"双引号\" '单引号'\n第二行\t{{{ \\ }} <&>"
	vhost := frptest.Port(t)
	l.mustApply(l.frps(2, func(c obj) { c["vhostHTTPPort"] = vhost }))
	web := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "web") })}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go web.Serve(ln)
	defer web.Close()
	const password = `{{"x"}} "引号" \ 0`
	l.mustApply(l.frpc(2, func(c obj) {
		c["proxies"] = append(c["proxies"].([]any), obj{"name": "tun_web", "type": "http", "localIP": "127.0.0.1",
			"localPort": ln.Addr().(*net.TCPAddr).Port, "customDomains": []any{"test.example"},
			"httpUser": "{{user}}", "httpPassword": password, "metadatas": obj{"note": nasty}})
	}))
	get := func(pw string) int {
		req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/", vhost), nil)
		req.Host = "test.example"
		req.SetBasicAuth("{{user}}", pw)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	frptest.Eventually(t, "用原样口令访问", func() bool { return get(password) == http.StatusOK })
	if got := get("x"); got != http.StatusUnauthorized {
		t.Fatalf("错误口令应被拒绝，实际 %d", got)
	}
	adm, ok := l.Admin("ins_c")
	if !ok {
		t.Fatal("frpc 未运行")
	}
	req, _ := http.NewRequest(http.MethodGet, adm.URL+"/api/proxy/tun_web/config", nil)
	req.SetBasicAuth(adm.User, adm.Password)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var def struct {
		HTTP struct{ Metadatas map[string]string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&def); err != nil || def.HTTP.Metadatas["note"] != nasty {
		t.Fatalf("frpc 实际加载的内容不一致: %q %v", def.HTTP.Metadatas["note"], err)
	}
}

func TestProcessCrashIsRestarted(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	epoch := l.report("ins_s").Epoch
	if err := syscall.Kill(l.pid("ins_s"), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	frptest.Eventually(t, "frps 重启", func() bool {
		r := l.report("ins_s")
		return r.State == protocol.StateRunning && r.Epoch != epoch
	})
	l.tunnelWorks("A", l.remoteA)
	frptest.Eventually(t, "崩溃与恢复事件", func() bool { return l.hasEvent("instance.crashed") && l.hasEvent("instance.recovered") })
}

func TestStopRestartAndRemove(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	control := func(id string, a protocol.ControlAction) {
		t.Helper()
		if _, e := l.exec("cmd_"+string(a), protocol.TypeInstanceControl, protocol.InstanceControl{InstanceID: id, Action: a}); e != nil {
			t.Fatal(e)
		}
	}
	pid := l.pid("ins_c")
	control("ins_c", protocol.ActionRestart)
	if l.pid("ins_c") == pid {
		t.Fatal("没有重启")
	}
	control("ins_c", protocol.ActionStop)
	if r := l.report("ins_c"); r.State != protocol.StateStopped || r.DesiredState != protocol.DesiredStopped || l.pid("ins_c") != 0 {
		t.Fatalf("没有停止: %+v", r)
	}
	// 停止期间下发只更新文件，不启动进程。
	c := l.frpc(2, func(c obj) { c["transport"] = obj{"poolCount": 2} })
	c.DesiredState = protocol.DesiredStopped
	if r := l.mustApply(c); r.Report.AppliedRevision != 2 || l.pid("ins_c") != 0 {
		t.Fatalf("停止期间下发: %+v", r)
	}
	// 停止状态在 agent 重启后保持，其余实例自动恢复。
	l.stop()
	l.agentUnderTest = startAgent(t, l.Dir)
	frptest.Eventually(t, "frps 随 agent 启动", func() bool { return l.report("ins_s").State == protocol.StateRunning })
	if l.pid("ins_c") != 0 {
		t.Fatal("已停止的实例被启动")
	}
	control("ins_c", protocol.ActionStart)
	l.tunnelWorks("A", l.remoteA)

	for range 2 { // 重复删除也算成功
		if _, e := l.exec("cmd_rm", protocol.TypeInstanceRemove, protocol.InstanceRemove{InstanceID: "ins_c"}); e != nil {
			t.Fatal(e)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(l.Dir, "instances", "*")); len(left) != 1 || processes(l.Dir+"/instances/ins_c") != 0 {
		t.Fatalf("实例没有删干净: %v", left)
	}
	_, e := l.exec("cmd_x", protocol.TypeInstanceControl, protocol.InstanceControl{InstanceID: "ins_c", Action: protocol.ActionStart})
	wantCode(t, e, protocol.ErrInstanceNotFound)
	_, e = l.exec("cmd_y", protocol.TypeInstanceUpgrade, obj{})
	wantCode(t, e, protocol.ErrUnsupported)
}

// processes 统计命令行中含 text 的进程数。
func processes(text string) int {
	n := 0
	files, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, f := range files {
		if raw, err := os.ReadFile(f); err == nil && bytes.Contains(raw, []byte(text)) {
			n++
		}
	}
	return n
}

// ---------- 切换中途强制结束 ----------

const (
	envDir   = "ZFRP_CRASH_DIR"
	envPoint = "ZFRP_CRASH_POINT"
	envPlan  = "ZFRP_CRASH_PLAN"
)

func TestMain(m *testing.M) {
	if os.Getenv(envDir) != "" {
		crashingAgent()
	}
	os.Exit(m.Run())
}

// crashingAgent 是独立进程中的 agent：依次执行命令，执行最后一条时在指定位置杀死自己。
func crashingAgent() {
	raw, err := os.ReadFile(os.Getenv(envPlan))
	var plan []protocol.InstanceApply
	s, err2 := New(Options{Dir: os.Getenv(envDir), Log: slog.New(slog.DiscardHandler)})
	if err := errors.Join(err, json.Unmarshal(raw, &plan), err2); err != nil {
		fmt.Println(err)
		os.Exit(3)
	}
	s.time = testTiming
	go s.Run(context.Background())
	for n, c := range plan {
		if n == len(plan)-1 {
			s.fault = func(point string) {
				if point == os.Getenv(envPoint) {
					syscall.Kill(os.Getpid(), syscall.SIGKILL)
					select {}
				}
			}
		}
		payload, _ := json.Marshal(c)
		_, e := s.Execute(context.Background(), fmt.Sprintf("cmd_%d", c.Revision), protocol.TypeInstanceApply, payload, nil)
		fmt.Println("结果", c.Revision, e)
	}
	os.Exit(4) // 没有到达指定位置
}

func TestKilledDuringSwitch(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	b, remoteB, remoteC := frptest.Echo(t, "B"), frptest.Port(t), frptest.Port(t)
	first := l.frpc(1, func(c obj) { c["proxies"] = []any{tcpProxy("tun_b", b, remoteB)} })
	change := map[string]func(obj){
		"reload":  func(c obj) { c["proxies"] = []any{tcpProxy("tun_c", b, remoteC)} },
		"restart": func(c obj) { c["proxies"], c["transport"] = []any{tcpProxy("tun_c", b, remoteC)}, obj{"poolCount": 2} },
		"失败回滚":    func(c obj) { c["serverPort"] = 1 },
	}
	for _, c := range []struct{ change, point string }{
		{"reload", "marked"}, {"reload", "renamed"}, {"reload", "promoted"}, {"reload", "activated"},
		{"restart", "promoted"}, {"restart", "activated"},
		{"失败回滚", "rollback"}, {"失败回滚", "restored"},
	} {
		t.Run(c.change+"/"+c.point, func(t *testing.T) {
			dir := t.TempDir()
			next := l.frpc(2, change[c.change])
			runUntilKilled(t, dir, c.point, first, next)

			a := startAgent(t, dir)
			frptest.Eventually(t, "旧隧道自动恢复", func() bool { return frptest.Read(remoteB) == "B" })
			r := a.report("ins_c")
			if r.AppliedRevision != 1 || r.AppliedDigest != first.Digest || r.HighestRevision != 2 {
				t.Fatalf("状态不一致: %+v", r)
			}
			var src source
			if err := readJSON(filepath.Join(dir, "instances", "ins_c", "current", "source.json"), &src); err != nil || src.Config != first.Config {
				t.Fatalf("配置文件不是切换前的内容: %v", err)
			}
			if frptest.Read(remoteC) != "" {
				t.Fatal("中断的新配置仍在生效")
			}
			if !a.hasEvent("config.interrupted") {
				t.Fatal("没有上报中断事件")
			}
			_, e := a.exec("cmd_2", protocol.TypeInstanceApply, next) // 面板重发原命令
			wantCode(t, e, protocol.ErrInterrupted)
			next.Revision = 3
			if c.change != "失败回滚" {
				a.mustApply(next)
				frptest.Eventually(t, "重新下发后生效", func() bool { return frptest.Read(remoteC) == "B" })
			}
		})
	}
	t.Run("首次安装", func(t *testing.T) {
		dir := t.TempDir()
		runUntilKilled(t, dir, "promoted", first)
		a := startAgent(t, dir)
		if r := a.report("ins_c"); r.AppliedRevision != 0 || r.State != protocol.StateStopped {
			t.Fatalf("首次安装中断后状态不正确: %+v", r)
		}
		first.Revision = 2
		a.mustApply(first)
		frptest.Eventually(t, "重新下发后生效", func() bool { return frptest.Read(remoteB) == "B" })
	})
}

func runUntilKilled(t *testing.T, dir, point string, plan ...protocol.InstanceApply) {
	t.Helper()
	raw, _ := json.Marshal(plan)
	file := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), envDir+"="+dir, envPoint+"="+point, envPlan+"="+file)
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("agent 没有在 %s 处被结束: %v\n%s", point, err, out)
	}
	frptest.Eventually(t, "frp 随 agent 一起结束", func() bool { return processes(dir) == 0 })
}
