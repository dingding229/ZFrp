package link

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/node/nodetest"
)

func enqueue(t *testing.T, p *nodetest.Panel, nodeID, instance string) string {
	t.Helper()
	cmdID, err := p.Node.Enqueue(t.Context(), p.DB, nodeID, protocol.TypeInstanceControl, protocol.InstanceControl{InstanceID: instance, Action: protocol.ActionRestart})
	if err != nil {
		t.Fatal(err)
	}
	return cmdID
}

func commandStatus(t *testing.T, p *nodetest.Panel, cmdID string) string {
	var s, code string
	if err := p.DB.QueryRow(`SELECT status, error_code FROM node_commands WHERE id = ?`, cmdID).Scan(&s, &code); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSuffix(s+"/"+code, "/")
}

func countEvents(p *nodetest.Panel, typ string) int {
	return p.Count(`SELECT COUNT(*) FROM node_events WHERE type = ?`, typ)
}

// 断网、面板重启和重复下发穿插发生时，每条命令恰好执行一次，且面板最终得到全部结果。
func TestExactlyOnceUnderFaults(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	results := map[string]int{}
	p := nodetest.New(t, func(m *node.Module) {
		m.Handle(protocol.TypeResult, func(_ context.Context, _ string, e protocol.Envelope) error {
			mu.Lock()
			defer mu.Unlock()
			results[e.ReplyTo]++
			return nil
		})
	})
	net := newProxy(t, p.URL)
	runs := map[string]int{}
	running := map[string]bool{}
	d := newDevice(t, net.url, p.Code("a", ""), func(l *Link) {
		l.Handle(protocol.TypeInstanceControl, func(ctx context.Context, cmd protocol.Envelope, _ func(string)) (any, error) {
			key := instanceOf(cmd)
			mu.Lock()
			if running[key] {
				t.Error("同一实例的命令并行执行")
			}
			runs[cmd.ID]++
			running[key] = true
			mu.Unlock()
			time.Sleep(3 * time.Millisecond)
			mu.Lock()
			running[key] = false
			mu.Unlock()
			return protocol.InstanceReport{InstanceID: key}, nil
		})
	}).start().online(p)

	var ids []string
	for i := range 60 {
		ids = append(ids, enqueue(t, p, d.nodeID(), []string{"i1", "i2", "i3"}[i%3]))
		switch i % 20 {
		case 5:
			net.cut()
		case 9:
			net.restore()
		case 15:
			p.Stop()
			p.Start()
		}
		time.Sleep(2 * time.Millisecond)
	}
	eventually(t, "全部命令完成", func() bool {
		return p.Count(`SELECT COUNT(*) FROM node_commands WHERE status = 'succeeded'`) == len(ids)
	})
	mu.Lock()
	defer mu.Unlock()
	for _, cmdID := range ids {
		if runs[cmdID] != 1 {
			t.Errorf("%s 执行了 %d 次", cmdID, runs[cmdID])
		}
		if results[cmdID] < 1 {
			t.Errorf("%s 没有结果", cmdID)
		}
	}
}

// 执行期间断网：命令不中断，恢复后面板得到原来的结果。
func TestDisconnectDuringCommand(t *testing.T) {
	t.Parallel()
	p := nodetest.New(t, nil)
	net := newProxy(t, p.URL)
	started, finish := make(chan string, 10), make(chan struct{})
	d := newDevice(t, net.url, p.Code("a", ""), func(l *Link) {
		l.Handle(protocol.TypeInstanceControl, func(ctx context.Context, cmd protocol.Envelope, _ func(string)) (any, error) {
			started <- cmd.ID
			<-finish
			return nil, ctx.Err()
		})
	}).start().online(p)
	first := enqueue(t, p, d.nodeID(), "i")
	<-started
	net.cut()
	eventually(t, "离线", func() bool { return !p.Node.Online(d.nodeID()) })
	net.restore()
	d.online(p) // 命令仍在执行，此时面板会重发
	second := enqueue(t, p, d.nodeID(), "i")
	eventually(t, "第二条已送达", func() bool { return commandStatus(t, p, second) == "sent" })
	time.Sleep(50 * time.Millisecond)
	close(finish)
	eventually(t, "命令完成", func() bool {
		return commandStatus(t, p, first) == "succeeded" && commandStatus(t, p, second) == "succeeded"
	})
	// 同一实例依次执行：若重发的命令被再次排队，会排在第二条之前。
	if next := <-started; next != second || len(started) != 0 {
		t.Fatal("重发的命令被重复执行")
	}
}

// 执行期间 agent 重启：不擅自填写结果，重发后交回处理函数，由它给出最终结果且只保存这一次。
// 排队中尚未开始的命令在重启后执行。
func TestRestartDuringCommand(t *testing.T) {
	t.Parallel()
	p := nodetest.New(t, nil)
	started := make(chan struct{}, 10)
	var first atomic.Value
	var secondRuns, resumed atomic.Int32
	restarted := false
	d := newDevice(t, p.URL, p.Code("a", ""), nil)
	d.cfg = func(l *Link) {
		restarted := restarted
		l.Handle(protocol.TypeInstanceControl, func(ctx context.Context, cmd protocol.Envelope, _ func(string)) (any, error) {
			started <- struct{}{}
			if !restarted {
				first.Store(cmd.ID)
				<-ctx.Done()
				return nil, &protocol.Error{Code: protocol.ErrInternal, Message: "正在退出"} // 不是最终结果
			}
			if cmd.ID == first.Load() {
				resumed.Add(1)
				return nil, &protocol.Error{Code: protocol.ErrInterrupted, Message: "已恢复到切换前"}
			}
			secondRuns.Add(1)
			return nil, nil
		})
	}
	d.start().online(p)
	a, b := enqueue(t, p, d.nodeID(), "i"), enqueue(t, p, d.nodeID(), "i")
	<-started
	eventually(t, "第二条已送达", func() bool { return commandStatus(t, p, b) == "sent" })
	d.stop()
	if d.link.journal.result(a) != nil {
		t.Fatal("退出时的错误不应作为最终结果保存")
	}
	restarted = true
	d.start().online(p)
	eventually(t, "两条都有结果", func() bool {
		return commandStatus(t, p, a) == "failed/interrupted" && commandStatus(t, p, b) == "succeeded"
	})
	// 面板没有收到结果而再次重发时，返回保存的结果。
	d.stop()
	if _, err := p.DB.Exec(`UPDATE node_commands SET status = 'sent', error_code = '', finished_at = NULL`); err != nil {
		t.Fatal(err)
	}
	d.start().online(p)
	eventually(t, "再次得到结果", func() bool {
		return commandStatus(t, p, a) == "failed/interrupted" && commandStatus(t, p, b) == "succeeded"
	})
	if resumed.Load() != 1 || secondRuns.Load() != 1 {
		t.Fatalf("恢复 %d 次，第二条执行 %d 次", resumed.Load(), secondRuns.Load())
	}
}

// 结果写不进磁盘时不发送，恢复后再保存并发送，期间不重复执行。
func TestResultSavedBeforeSent(t *testing.T) {
	t.Parallel()
	p := nodetest.New(t, nil)
	var runs atomic.Int32
	d := newDevice(t, p.URL, p.Code("a", ""), func(l *Link) {
		l.Handle(protocol.TypeInstanceControl, func(context.Context, protocol.Envelope, func(string)) (any, error) {
			runs.Add(1)
			return nil, nil
		})
	}).start().online(p)
	block := d.dir.Path("commands.json")
	if err := os.MkdirAll(block+"/x", 0o700); err != nil { // 改名到非空目录必定失败
		t.Fatal(err)
	}
	cmdID := enqueue(t, p, d.nodeID(), "i")
	eventually(t, "已执行", func() bool { return runs.Load() == 1 })
	time.Sleep(100 * time.Millisecond)
	if s := commandStatus(t, p, cmdID); s != "sent" {
		t.Fatalf("结果未落盘就已发送: %s", s)
	}
	if err := os.RemoveAll(block); err != nil {
		t.Fatal(err)
	}
	eventually(t, "命令完成", func() bool { return commandStatus(t, p, cmdID) == "succeeded" })
	if runs.Load() != 1 {
		t.Fatalf("执行了 %d 次", runs.Load())
	}
}

// 新密钥写盘后、结果保存前崩溃：重发必须得到同一哈希。
func TestRotateSameCommandSameHash(t *testing.T) {
	t.Parallel()
	l := newLink(t, newDevice(t, "", "", nil).dir, "http://127.0.0.1:1", "")
	rotate := func(cmdID string) any {
		v, err := l.rotate(protocol.Envelope{ID: cmdID})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	first := rotate("a")
	l = newLink(t, l.dir, "http://127.0.0.1:1", "") // 只剩磁盘上的内容
	if rotate("a") != first {
		t.Fatal("同一命令得到不同哈希")
	}
	if rotate("b") == first {
		t.Fatal("新的命令应生成新密钥")
	}
}

func TestCommandErrors(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	got := map[string]protocol.Envelope{}
	p := nodetest.New(t, func(m *node.Module) {
		for _, typ := range []protocol.Type{protocol.TypeResult, protocol.TypeProgress} {
			m.Handle(typ, func(_ context.Context, _ string, e protocol.Envelope) error {
				mu.Lock()
				defer mu.Unlock()
				got[string(e.Type)+e.ReplyTo] = e
				return nil
			})
		}
	})
	d := newDevice(t, p.URL, p.Code("a", ""), func(l *Link) {
		l.Handle(protocol.TypeInstanceControl, func(_ context.Context, cmd protocol.Envelope, progress func(string)) (any, error) {
			progress("checking")
			switch instanceOf(cmd) {
			case "protocol":
				return protocol.InstanceReport{HighestRevision: 7}, &protocol.Error{Code: protocol.ErrStaleRevision, Message: "旧"}
			case "plain":
				return nil, errors.New("open /secret/path: token=abc")
			case "large":
				return strings.Repeat("x", protocol.MaxMessageBytes), nil
			}
			panic("token=abc")
		})
	}).start().online(p)
	for instance, want := range map[string]string{"protocol": "failed/stale_revision", "plain": "failed/internal", "large": "failed/internal", "panic": "failed/internal"} {
		cmdID := enqueue(t, p, d.nodeID(), instance)
		eventually(t, instance, func() bool { return commandStatus(t, p, cmdID) == want })
		mu.Lock()
		r := got["result"+cmdID]
		if strings.Contains(r.Error.Message, "token") {
			t.Errorf("%s 泄露内部信息: %s", instance, r.Error.Message)
		}
		if v, err := protocol.Decode[protocol.InstanceReport](r); instance == "protocol" && (err != nil || v.HighestRevision != 7) {
			t.Errorf("应附带当前状态: %s", r.Payload)
		}
		if got["progress"+cmdID].ID == "" {
			t.Errorf("%s 没有进度", instance)
		}
		mu.Unlock()
	}
	// 没有注册处理函数的命令。
	cmdID, err := p.Node.Enqueue(t.Context(), p.DB, d.nodeID(), protocol.TypeInstanceRemove, protocol.InstanceRemove{InstanceID: "i"})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "unsupported", func() bool { return commandStatus(t, p, cmdID) == "failed/unsupported" })
}

func TestTransientCommands(t *testing.T) {
	t.Parallel()
	p := nodetest.New(t, nil)
	cancelled := make(chan struct{})
	entered := make(chan struct{})
	d := newDevice(t, p.URL, p.Code("a", ""), func(l *Link) {
		l.Capability(protocol.CapLogs)
		l.Handle(protocol.TypeLogsQuery, func(ctx context.Context, cmd protocol.Envelope, _ func(string)) (any, error) {
			if q, _ := protocol.Decode[protocol.LogsQuery](cmd); q.InstanceID == "slow" {
				close(entered)
				<-ctx.Done()
				close(cancelled)
				return nil, ctx.Err()
			}
			return protocol.LogsResult{NextCursor: "c"}, nil
		})
	}).start().online(p)
	r, err := p.Node.Call(t.Context(), d.nodeID(), protocol.TypeLogsQuery, protocol.LogsQuery{})
	if v, _ := protocol.Decode[protocol.LogsResult](r); err != nil || v.NextCursor != "c" {
		t.Fatal(r, err)
	}
	if _, err := p.Node.Call(t.Context(), d.nodeID(), protocol.TypeLogsSubscribe, protocol.LogsSubscribe{}); err == nil {
		t.Fatal("未实现的命令应报错")
	}
	go p.Node.Call(t.Context(), d.nodeID(), protocol.TypeLogsQuery, protocol.LogsQuery{InstanceID: "slow"})
	<-entered
	p.Stop() // 断线后日志类命令立即取消
	<-cancelled
	if len(d.link.journal.entries) != 0 {
		t.Fatal("日志类命令不应落盘")
	}
	p.Start()
}

func TestRotateCredential(t *testing.T) {
	t.Parallel()
	p := nodetest.New(t, nil)
	d := newDevice(t, p.URL, p.Code("a", ""), nil).start().online(p)
	old := d.link.identity().Secret
	if s := p.Do("POST", "/nodes/"+d.nodeID()+"/credential/rotate", nil, nil); s != 202 {
		t.Fatal(s)
	}
	eventually(t, "更换完成", func() bool {
		i := d.link.identity()
		return i.Secret != old && i.Next == nil && p.Count(`SELECT COUNT(*) FROM node_commands WHERE status = 'succeeded'`) == 1
	})
	d.online(p)
	if raw, _ := os.ReadFile(d.dir.Path("identity.json")); strings.Contains(string(raw), old) {
		t.Fatal("旧密钥仍在磁盘上")
	}
	if n := p.Count(`SELECT COUNT(*) FROM node_credentials WHERE status = 'active'`); n != 1 {
		t.Fatalf("生效的凭证 %d 个", n)
	}
	if _, err := d.link.dial(t.Context(), d.nodeID()+"."+old); !errors.Is(err, errRevoked) {
		t.Fatalf("旧凭证应失效: %v", err)
	}
	if countEvents(p, "node.duplicate_connection") != 0 {
		t.Fatal("更换凭证不应触发重复连接警告")
	}
}

// 更换凭证时，确认丢失、agent 重启都能从断点继续。
func TestRotateResumes(t *testing.T) {
	t.Parallel()
	t.Run("确认丢失", func(t *testing.T) { t.Parallel(); testRotateResumes(t, false) })
	// 新凭证握手时面板已启用它，但 agent 没有收到 welcome，仍以为尚未确认。
	t.Run("首个 welcome 丢失", func(t *testing.T) { t.Parallel(); testRotateResumes(t, true) })
}

func testRotateResumes(t *testing.T, welcomeLost bool) {
	p := nodetest.New(t, nil)
	d := newDevice(t, p.URL, p.Code("a", ""), nil).start().online(p)
	old := d.link.identity().Secret
	// 面板已收到结果并保存新哈希，但 agent 没有收到确认就重启。
	cmdID, err := p.Node.Enqueue(t.Context(), p.DB, d.nodeID(), protocol.TypeCredentialRotate, protocol.CredentialRotate{})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "更换完成", func() bool { return commandStatus(t, p, cmdID) == "succeeded" })
	eventually(t, "本地更新", func() bool { return d.link.identity().Next == nil })
	d.stop()
	eventually(t, "离线", func() bool { return !p.Node.Online(d.nodeID()) })

	// 把两端都恢复到“新哈希已保存、确认未送达”的状态。
	current := d.link.identity()
	for _, q := range []string{
		`UPDATE node_credentials SET status = 'pending' WHERE status = 'active'`,
		`UPDATE node_credentials SET status = 'active', revoked_at = NULL WHERE status = 'revoked'`,
		`UPDATE node_commands SET status = 'sent', finished_at = NULL`,
	} {
		if _, err := p.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.link.updateIdentity(func(i *identity) {
		i.Secret, i.Next = old, &nextSecret{Secret: current.Secret, CommandID: cmdID}
	}); err != nil {
		t.Fatal(err)
	}
	if welcomeLost {
		ws, err := d.link.dial(t.Context(), d.nodeID()+"."+current.Secret)
		if err != nil {
			t.Fatal(err)
		}
		hello, _ := protocol.NewEnvelope("h", protocol.TypeHello, "", protocol.Hello{ProtocolMin: 1, ProtocolMax: 1})
		raw, _ := json.Marshal(hello)
		if err := ws.Write(t.Context(), websocket.MessageText, raw); err != nil {
			t.Fatal(err)
		}
		eventually(t, "面板已启用新凭证", func() bool { return commandStatus(t, p, cmdID) == "succeeded" })
		ws.CloseNow()
	}
	d.start()
	eventually(t, "继续完成更换", func() bool {
		i := d.link.identity()
		return i.Next == nil && i.Secret == current.Secret && commandStatus(t, p, cmdID) == "succeeded"
	})
	d.online(p)
}

// 面板不认识已确认的新密钥时（例如恢复了旧备份），退回旧密钥继续工作。
func TestRotateFallsBack(t *testing.T) {
	t.Parallel()
	p := nodetest.New(t, nil)
	d := newDevice(t, p.URL, p.Code("a", ""), nil).start().online(p)
	d.stop()
	old := d.link.identity().Secret
	if err := d.link.updateIdentity(func(i *identity) {
		i.Next = &nextSecret{Secret: protocol.NewSecret(), CommandID: "cmd_x", Confirmed: true}
	}); err != nil {
		t.Fatal(err)
	}
	d.start().online(p)
	eventually(t, "标记为未确认", func() bool { i := d.link.identity(); return i.Secret == old && !i.Next.Confirmed })
}

func TestRevokedThenReEnrolled(t *testing.T) {
	t.Parallel()
	p := nodetest.New(t, nil)
	d := newDevice(t, p.URL, p.Code("a", ""), nil).start().online(p)
	nodeID := d.nodeID()
	p.Do("POST", "/nodes/"+nodeID+"/credential/revoke", nil, nil)
	eventually(t, "断开", func() bool { d.link.mu.Lock(); defer d.link.mu.Unlock(); return d.link.sess == nil })
	time.Sleep(100 * time.Millisecond)
	if p.Node.Online(nodeID) {
		t.Fatal("吊销后重连成功")
	}
	if _, err := d.link.connect(t.Context()); !errors.Is(err, errRevoked) {
		t.Fatalf("应明确报告吊销: %v", err)
	}
	d.stop()

	d.code = strings.Repeat("0", 32) // 新注册码无效：保留原有凭证，不退出
	d.start()
	time.Sleep(100 * time.Millisecond)
	d.stop()
	if d.nodeID() != nodeID {
		t.Fatal("丢失了原有身份")
	}

	d.code = p.Code("", nodeID)
	d.start().online(p)
	if d.nodeID() != nodeID || p.Count(`SELECT COUNT(*) FROM nodes`) != 1 {
		t.Fatal("应重新接入原节点")
	}
	d.stop()
	d.start().online(p) // 注册码仍在环境变量中，不会重复使用
}

func TestEnrollmentErrors(t *testing.T) {
	t.Parallel()
	p := nodetest.New(t, nil)
	for _, code := range []string{"", "bad"} {
		l := newLink(t, newDevice(t, p.URL, "", nil).dir, p.URL, code)
		if err := l.Run(t.Context()); !errors.Is(err, ErrNeedsEnrollment) {
			t.Errorf("%q: %v", code, err)
		}
	}
}

// 面板已处理注册但响应丢失，期间 agent 还重启过：重试得到同一节点。
func TestEnrollResponseLost(t *testing.T) {
	t.Parallel()
	p := nodetest.New(t, nil)
	var calls atomic.Int32
	lossy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == protocol.EnrollPath && calls.Add(1) <= 3 {
			req, _ := http.NewRequest(r.Method, p.URL+r.URL.Path, r.Body)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				resp.Body.Close()
			}
			panic(http.ErrAbortHandler)
		}
		http.Redirect(w, r, p.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer lossy.Close()
	d := newDevice(t, lossy.URL, p.Code("a", ""), nil).start()
	eventually(t, "多次重试", func() bool { return calls.Load() >= 6 })
	if d.link.identity().enrolled() {
		t.Fatal("不应跟随跳转发送注册码")
	}
	d.stop()
	d.url = p.URL
	d.start().online(p)
	if n := p.Count(`SELECT COUNT(*) FROM nodes`); n != 1 {
		t.Fatalf("节点数 %d", n)
	}
}

func TestTwoAgentsSameCredential(t *testing.T) {
	t.Parallel()
	p := nodetest.New(t, nil)
	first := newDevice(t, p.URL, p.Code("a", ""), nil).start().online(p)
	second := newDevice(t, p.URL, first.code, nil)
	raw, err := os.ReadFile(first.dir.Path("identity.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(second.dir.Path("identity.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	second.start()
	eventually(t, "警告事件", func() bool { return countEvents(p, "node.duplicate_connection") == 1 })
	eventually(t, "旧连接断开", func() bool { first.link.mu.Lock(); defer first.link.mu.Unlock(); return first.link.sess == nil })
	second.online(p)
}

// fakePanel 让握手以指定方式结束。
func fakePanel(t *testing.T, serve func(ws *websocket.Conn)) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		ws.Read(r.Context()) // hello
		serve(ws)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestIncompatiblePanel(t *testing.T) {
	t.Parallel()
	welcome := func(v int) func(*websocket.Conn) {
		return func(ws *websocket.Conn) {
			e, _ := protocol.NewEnvelope("m", protocol.TypeWelcome, "", protocol.Welcome{Protocol: v, HeartbeatSeconds: 1})
			raw, _ := json.Marshal(e)
			ws.Write(context.Background(), websocket.MessageText, raw)
			ws.Read(context.Background())
		}
	}
	for why, tc := range map[string]struct {
		serve func(*websocket.Conn)
		want  error
		text  string
	}{
		"面板拒绝版本": {func(ws *websocket.Conn) {
			ws.Close(protocol.CloseVersionUnsupported, "panel supports protocol 7-8, agent 1-1")
		}, errVersion, "7-8"},
		"面板选了不支持的版本": {welcome(99), errVersion, "99"},
		"凭证已吊销":      {func(ws *websocket.Conn) { ws.Close(protocol.CloseCredentialRevoked, "") }, errRevoked, ""},
		"被取代":        {func(ws *websocket.Conn) { ws.Close(protocol.CloseReplaced, "") }, errReplaced, ""},
	} {
		d := newDevice(t, "", "", nil)
		l := newLink(t, d.dir, fakePanel(t, tc.serve), "")
		l.ident = identity{NodeID: "n", Secret: protocol.NewSecret()}
		if _, err := l.connect(t.Context()); !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.text) {
			t.Errorf("%s: %v", why, err)
		}
	}
}

// 命令在实例队列中等到过期：不执行，结果先保存；即使面板再以新的有效期重发，也不执行。
func TestExpiredWhileQueued(t *testing.T) {
	t.Parallel()
	p := nodetest.New(t, nil)
	var release atomic.Value // time.Time，第一条命令在此之前不返回
	runs := make(chan string, 10)
	d := newDevice(t, p.URL, p.Code("a", ""), func(l *Link) {
		l.Handle(protocol.TypeInstanceControl, func(_ context.Context, cmd protocol.Envelope, _ func(string)) (any, error) {
			runs <- cmd.ID
			time.Sleep(time.Until(release.Load().(time.Time)))
			return nil, nil
		})
	}).start().online(p)
	d.stop()
	eventually(t, "离线", func() bool { return !p.Node.Online(d.nodeID()) })
	first, late := enqueue(t, p, d.nodeID(), "i"), enqueue(t, p, d.nodeID(), "i")
	expires := time.Now().Add(3 * time.Second)
	release.Store(expires.Add(200 * time.Millisecond))
	setExpiry := func(at time.Time) {
		t.Helper()
		if _, err := p.DB.Exec(`UPDATE node_commands SET status = 'sent', error_code = '', finished_at = NULL, expires_at = ? WHERE id = ?`, at.UnixMilli(), late); err != nil {
			t.Fatal(err)
		}
	}
	setExpiry(expires)
	d.start().online(p)
	eventually(t, "两条都有结果", func() bool {
		return commandStatus(t, p, first) == "succeeded" && commandStatus(t, p, late) == "expired/expired"
	})
	if d.link.journal.result(late) == nil {
		t.Fatal("到期结果应由 agent 保存")
	}
	d.stop()
	eventually(t, "离线", func() bool { return !p.Node.Online(d.nodeID()) })
	setExpiry(time.Now().Add(time.Hour))
	d.start().online(p)
	eventually(t, "再次得到同一结果", func() bool { return commandStatus(t, p, late) == "expired/expired" })
	if only := <-runs; only != first || len(runs) != 0 {
		t.Fatal("过期的命令被执行")
	}
}

// 鉴权通过后才得知凭证已失效（关闭码 4401）时，同样改用下一个密钥。
func TestNextSecretAfterClose(t *testing.T) {
	t.Parallel()
	old, next := protocol.NewSecret(), protocol.NewSecret()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		ws.Read(r.Context()) // hello
		if strings.HasSuffix(r.Header.Get("Authorization"), old) {
			ws.Close(protocol.CloseCredentialRevoked, "")
			return
		}
		e, _ := protocol.NewEnvelope("m", protocol.TypeWelcome, "", protocol.Welcome{Protocol: 1, HeartbeatSeconds: 1})
		raw, _ := json.Marshal(e)
		ws.Write(r.Context(), websocket.MessageText, raw)
		ws.Close(websocket.StatusGoingAway, "")
	}))
	defer srv.Close()
	l := newLink(t, newDevice(t, "", "", nil).dir, srv.URL, "")
	l.ident = identity{NodeID: "n", Secret: old, Next: &nextSecret{Secret: next, CommandID: "c"}}
	if _, err := l.connect(t.Context()); errors.Is(err, errRevoked) {
		t.Fatal(err)
	}
	if i := l.identity(); i.Secret != next || i.Next != nil {
		t.Fatal("没有改用新密钥")
	}
}

// 收到确认却写不进磁盘时断开重连：面板只确认一次，留在原连接上会一直等不到结果。
func TestConfirmedWriteFails(t *testing.T) {
	t.Parallel()
	l := newLink(t, newDevice(t, "", "", nil).dir, "http://127.0.0.1:1", "")
	l.ident = identity{NodeID: "n", Secret: protocol.NewSecret(), Next: &nextSecret{Secret: protocol.NewSecret(), CommandID: "c"}}
	r := newResult("c", nil, nil)
	if err := l.journal.save("c", r); err != nil {
		t.Fatal(err)
	}
	block := l.dir.Path("identity.json")
	if err := os.MkdirAll(block+"/x", 0o700); err != nil {
		t.Fatal(err)
	}
	ack := func() error {
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		(&session{l: l, ctx: ctx, cancel: cancel}).acked(r.ID)
		return context.Cause(ctx)
	}
	if err := ack(); err == nil || errors.Is(err, errRotated) || l.identity().Next.Confirmed {
		t.Fatalf("应断开重试: %v", err)
	}
	if err := os.RemoveAll(block); err != nil {
		t.Fatal(err)
	}
	if err := ack(); !errors.Is(err, errRotated) || !l.identity().Next.Confirmed {
		t.Fatalf("恢复后应完成: %v", err)
	}
}

func TestCorruptIdentity(t *testing.T) {
	t.Parallel()
	d := newDevice(t, "", "", nil)
	path := d.dir.Path("identity.json")
	if err := os.WriteFile(path, []byte(`{"secret":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := newLink(t, d.dir, "http://127.0.0.1:1", "").Run(t.Context()); !errors.Is(err, ErrNeedsEnrollment) {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(path + ".corrupt"); err != nil || string(raw) != `{"secret":` {
		t.Fatalf("应保留损坏的文件: %q %v", raw, err)
	}
	// 不是内容损坏而是读不出来时，不移动文件，也不当作尚未接入。
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := newLink(t, d.dir, "http://127.0.0.1:1", "code").Run(t.Context()); err == nil || errors.Is(err, ErrNeedsEnrollment) {
		t.Fatal(err)
	}
}

// 日志查询过多时立即回复繁忙，不无限排队。
func TestQueryLimit(t *testing.T) {
	t.Parallel()
	p := nodetest.New(t, nil)
	d := newDevice(t, p.URL, p.Code("a", ""), func(l *Link) {
		l.Capability(protocol.CapLogs)
		l.Handle(protocol.TypeLogsQuery, func(ctx context.Context, _ protocol.Envelope, _ func(string)) (any, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
	}).start().online(p)
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	for range waitingQueries {
		wg.Go(func() { p.Node.Call(ctx, d.nodeID(), protocol.TypeLogsQuery, protocol.LogsQuery{}) })
	}
	eventually(t, "占满", func() bool {
		d.link.mu.Lock()
		defer d.link.mu.Unlock()
		return d.link.sess != nil && len(d.link.sess.waiting) == waitingQueries
	})
	_, err := p.Node.Call(ctx, d.nodeID(), protocol.TypeLogsQuery, protocol.LogsQuery{})
	if e, ok := errors.AsType[*protocol.Error](err); !ok || !strings.Contains(e.Message, "繁忙") {
		t.Fatal(err)
	}
}

func TestReplyLimit(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancelCause(t.Context())
	s := &session{ctx: ctx, cancel: cancel, replies: make(chan struct{}, 1)}
	s.replies <- struct{}{}
	s.goSend(protocol.Envelope{})
	if ctx.Err() == nil {
		t.Fatal("回复堆积时应断开")
	}
}

func TestHandshakeRejectionBackoffIsBounded(t *testing.T) {
	var retry retryRejected
	for _, seconds := range []int{1, 2, 4, 8, 16, 32, 60, 60} {
		d := retry.next(defaultTiming)
		base := time.Duration(seconds) * time.Second
		if d < base/2 || d >= 3*base/2 {
			t.Fatalf("retry %v outside jitter range for %v", d, base)
		}
	}
	for range 3 {
		if d := retry.next(defaultTiming); d != 15*time.Minute {
			t.Fatalf("repeated rejection delay = %v", d)
		}
	}
}
