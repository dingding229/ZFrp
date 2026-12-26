package node_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/id"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/node/nodetest"
	"github.com/dingding229/ZFrp/backend/internal/settings"
)

// results 收集交给业务模块的命令结果。
type results struct {
	mu   sync.Mutex
	got  []protocol.Envelope
	fail int // 前几次返回错误
}

func (r *results) handle(_ context.Context, _ string, e protocol.Envelope) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail > 0 {
		r.fail--
		return errors.New("数据库忙")
	}
	r.got = append(r.got, e)
	return nil
}

func (r *results) list() []protocol.Envelope {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.got)
}

func apply(instance string, rev int64) protocol.InstanceApply {
	return protocol.InstanceApply{InstanceID: instance, Kind: protocol.KindFRPC, Revision: rev, Config: `{"x":"<{{>"}`, AuthToken: "tok-secret"}
}

func enqueue(t *testing.T, p *nodetest.Panel, nodeID string, typ protocol.Type, payload any) string {
	t.Helper()
	cmdID, err := p.Node.Enqueue(t.Context(), p.DB, nodeID, typ, payload)
	if err != nil {
		t.Fatal(err)
	}
	return cmdID
}

func status(p *nodetest.Panel, cmdID string) string {
	var s, code string
	if err := p.DB.QueryRow(`SELECT status, error_code FROM node_commands WHERE id = ?`, cmdID).Scan(&s, &code); err != nil {
		return err.Error()
	}
	return strings.TrimSuffix(s+"/"+code, "/")
}

func TestEnqueueFollowsTransaction(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	c := newNode(t, p, "a")
	conn := connect(t, p, c)
	var rolledBack, committed string
	boom := errors.New("回滚")
	err := p.DB.Tx(t.Context(), func(tx *sql.Tx) (err error) {
		rolledBack, err = p.Node.Enqueue(t.Context(), tx, c.nodeID, protocol.TypeInstanceApply, apply("i1", 1))
		if err != nil {
			return err
		}
		time.Sleep(100 * time.Millisecond) // 若提前发送，此时已经发出
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if err := p.DB.Tx(t.Context(), func(tx *sql.Tx) (err error) {
		committed, err = p.Node.Enqueue(t.Context(), tx, c.nodeID, protocol.TypeInstanceApply, apply("i1", 2))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	e := conn.recv()
	if e.ID != committed || e.ID == rolledBack {
		t.Fatalf("应只收到已提交的命令: %+v", e)
	}
	if v, err := protocol.Decode[protocol.InstanceApply](e); err != nil || v != apply("i1", 2) {
		t.Fatalf("内容不一致: %+v %v", v, err)
	}
	var sealed []byte
	if err := p.DB.QueryRow(`SELECT payload_enc FROM node_commands WHERE id = ?`, committed).Scan(&sealed); err != nil || strings.Contains(string(sealed), "tok-secret") {
		t.Fatalf("命令内容应加密保存: %v", err)
	}
}

// 没有结果的命令在每次重连、面板重启后以相同 ID 重发；得到结果后不再发送，也只通知一次。
func TestCommandResentUntilResult(t *testing.T) {
	t.Parallel()
	var r results
	p := newPanel(t, func(m *node.Module) { m.Handle(protocol.TypeResult, r.handle) })
	c := newNode(t, p, "a")
	cmdID := enqueue(t, p, c.nodeID, protocol.TypeInstanceControl, protocol.InstanceControl{InstanceID: "i1", Action: protocol.ActionStop})
	for i := range 3 {
		conn := connect(t, p, c)
		if e := conn.recv(); e.ID != cmdID || e.Type != protocol.TypeInstanceControl {
			t.Fatalf("第 %d 次: %+v", i, e)
		}
		if i == 1 {
			p.Stop()
			p.Start()
		}
		conn.ws.CloseNow()
	}
	conn := connect(t, p, c)
	conn.recv()
	for range 3 { // 重复的结果
		conn.send(protocol.TypeResult, cmdID, protocol.InstanceReport{InstanceID: "i1"})
	}
	eventually(t, "命令完成", func() bool { return status(p, cmdID) == "succeeded" })
	conn.ws.CloseNow()
	connect(t, p, c).silent()
	if got := r.list(); len(got) != 1 || got[0].ReplyTo != cmdID {
		t.Fatalf("结果通知 %d 次", len(got))
	}
}

// 处理函数暂时失败时，稍后重新取得结果，不需要等断线重连。
func TestResultRetriedWhenHandlerFails(t *testing.T) {
	t.Parallel()
	r := results{fail: 2}
	p := newPanel(t, func(m *node.Module) { m.Handle(protocol.TypeResult, r.handle) })
	c := newNode(t, p, "a")
	conn := connect(t, p, c)
	cmdID := enqueue(t, p, c.nodeID, protocol.TypeInstanceRemove, protocol.InstanceRemove{InstanceID: "i"})
	for range 3 {
		if e := conn.recv(); e.ID != cmdID {
			t.Fatalf("%+v", e)
		}
		conn.sendEnvelope(protocol.Envelope{ID: id.New("res"), Type: protocol.TypeResult, ReplyTo: cmdID, Error: &protocol.Error{Code: protocol.ErrInternal, Message: "x"}})
	}
	eventually(t, "命令完成", func() bool { return status(p, cmdID) == "failed/internal" })
	if len(r.list()) != 1 {
		t.Fatal("通知次数不符")
	}
}

// 一个节点不能冒充其他节点回复命令，也不能凭空更换凭证。
func TestForgedResults(t *testing.T) {
	t.Parallel()
	var r results
	p := newPanel(t, func(m *node.Module) {
		m.Handle(protocol.TypeResult, r.handle)
		m.Handle(protocol.TypeProgress, r.handle)
	})
	victim, evil := newNode(t, p, "victim"), newNode(t, p, "evil")
	cmdID := enqueue(t, p, victim.nodeID, protocol.TypeInstanceApply, apply("i1", 1))
	rotate := enqueue(t, p, victim.nodeID, protocol.TypeCredentialRotate, protocol.CredentialRotate{})
	conn := connect(t, p, evil)
	forged := protocol.CredentialRotateResult{SecretSHA256: hashOf(t, protocol.NewSecret())}
	conn.send(protocol.TypeResult, cmdID, protocol.ApplyResult{})
	conn.send(protocol.TypeProgress, cmdID, protocol.Progress{Stage: "switching"})
	conn.send(protocol.TypeResult, rotate, forged)
	conn.send(protocol.TypeResult, "cmd_none", forged)
	conn.send(protocol.TypeResult, "", forged)
	sync := conn.send(protocol.TypeEvent, "", protocol.Event{Level: protocol.LevelInfo, Type: "sync"})
	if e := conn.recv(); e.ReplyTo != sync { // 前面的消息已全部处理，且没有得到确认
		t.Fatalf("%+v", e)
	}
	if status(p, cmdID) != "pending" || status(p, rotate) != "pending" || len(r.list()) != 0 {
		t.Fatalf("伪造的结果被接受: %s %s %v", status(p, cmdID), status(p, rotate), r.list())
	}
	if n := p.Count(`SELECT COUNT(*) FROM node_credentials`); n != 2 {
		t.Fatalf("凭证数 %d", n)
	}
}

func TestSupersededUnsupportedExpired(t *testing.T) {
	t.Parallel()
	var r results
	p := newPanel(t, func(m *node.Module) { m.Handle(protocol.TypeResult, r.handle) })
	c := newNode(t, p, "a")
	old := enqueue(t, p, c.nodeID, protocol.TypeInstanceApply, apply("i1", 1))
	other := enqueue(t, p, c.nodeID, protocol.TypeInstanceApply, apply("i2", 1))
	latest := enqueue(t, p, c.nodeID, protocol.TypeInstanceApply, apply("i1", 2))
	upgrade := enqueue(t, p, c.nodeID, protocol.TypeInstanceUpgrade, protocol.InstanceUpgrade{Apply: apply("i1", 3)})
	frps := apply("i3", 1)
	frps.Kind = protocol.KindFRPS
	wrongKind := enqueue(t, p, c.nodeID, protocol.TypeInstanceApply, frps)
	restart := enqueue(t, p, c.nodeID, protocol.TypeInstanceControl, protocol.InstanceControl{InstanceID: "i1", Action: protocol.ActionRestart})
	if _, err := p.DB.Exec(`UPDATE node_commands SET expires_at = expires_at - 600000 WHERE id = ?`, restart); err != nil {
		t.Fatal(err) // 重启只有 10 分钟有效期，由发送时检查
	}
	expired := enqueue(t, p, c.nodeID, protocol.TypeInstanceControl, protocol.InstanceControl{InstanceID: "i1"})
	if _, err := p.DB.Exec(`UPDATE node_commands SET expires_at = 1 WHERE id = ?`, expired); err != nil {
		t.Fatal(err)
	}
	p.Node.Sweep(t.Context())

	conn := connect(t, p, c) // 只声明了 frpc 与 logs
	if a, b := conn.recv(), conn.recv(); a.ID != other || b.ID != latest {
		t.Fatalf("应按顺序只收到最新修订: %s %s", a.ID, b.ID)
	}
	want := map[string]string{old: "expired/superseded", other: "sent", latest: "sent",
		upgrade: "failed/unsupported", wrongKind: "failed/unsupported", expired: "expired/expired", restart: "expired/expired"}
	eventually(t, "命令状态", func() bool {
		for cmdID, s := range want {
			if status(p, cmdID) != s {
				return false
			}
		}
		return true
	})
	// 没有送达的命令也要给出结果，否则业务模块会一直等待。
	var got []string
	for _, e := range r.list() {
		got = append(got, e.ReplyTo+"/"+string(e.Error.Code))
	}
	slices.Sort(got)
	expect := []string{old + "/superseded", upgrade + "/unsupported", wrongKind + "/unsupported", expired + "/expired", restart + "/expired"}
	slices.Sort(expect)
	if !slices.Equal(got, expect) {
		t.Fatalf("结果 %v\n期望 %v", got, expect)
	}
	conn.silent()
}

// 升级未结束时暂缓同一实例的 apply，其他实例不受影响；重连后仍然如此。
func TestApplyWaitsForUpgrade(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	c := newNode(t, p, "a")
	dialUp := func() *agent {
		conn := open(t, p, c)
		h := hello()
		h.Capabilities = append(h.Capabilities, protocol.CapUpgrade)
		conn.send(protocol.TypeHello, "", h)
		conn.recv() // welcome
		return conn
	}
	upgrade := enqueue(t, p, c.nodeID, protocol.TypeInstanceUpgrade, protocol.InstanceUpgrade{Apply: apply("i1", 1)})
	held := enqueue(t, p, c.nodeID, protocol.TypeInstanceApply, apply("i1", 2))
	restart := enqueue(t, p, c.nodeID, protocol.TypeInstanceControl, protocol.InstanceControl{InstanceID: "i1", Action: protocol.ActionRestart})
	remove := enqueue(t, p, c.nodeID, protocol.TypeInstanceRemove, protocol.InstanceRemove{InstanceID: "i1"})
	other := enqueue(t, p, c.nodeID, protocol.TypeInstanceApply, apply("i2", 1))
	for range 2 {
		conn := dialUp()
		if a, b := conn.recv(), conn.recv(); a.ID != upgrade || b.ID != other {
			t.Fatalf("%s %s", a.ID, b.ID)
		}
		conn.silent()
	}
	conn := dialUp()
	conn.recv()
	conn.recv()
	conn.send(protocol.TypeResult, upgrade, protocol.ApplyResult{})
	for _, want := range []string{held, restart, remove} { // 后面的命令不得越过被暂缓的 apply
		if e := conn.recv(); e.ID != want {
			t.Fatalf("升级结束后应按原顺序发送: %+v", e)
		}
	}
}

// 启停、移除不需要前面有 apply 才受升级屏障限制；到期则依序放行。
func TestUpgradeBarrierExpiresWithoutApply(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	c := newNode(t, p, "upgrade")
	up := enqueue(t, p, c.nodeID, protocol.TypeInstanceUpgrade, protocol.InstanceUpgrade{Apply: apply("i1", 1)})
	stop := enqueue(t, p, c.nodeID, protocol.TypeInstanceControl, protocol.InstanceControl{InstanceID: "i1", Action: protocol.ActionStop})
	remove := enqueue(t, p, c.nodeID, protocol.TypeInstanceRemove, protocol.InstanceRemove{InstanceID: "i1"})
	conn := open(t, p, c)
	h := hello()
	h.Capabilities = append(h.Capabilities, protocol.CapUpgrade)
	conn.send(protocol.TypeHello, "", h)
	conn.recv()
	if got := conn.recv(); got.ID != up {
		t.Fatal(got)
	}
	// A canceled websocket Read closes the connection; inspect persisted delivery state instead.
	if got, next := status(p, stop), status(p, remove); got != "pending" || next != "pending" {
		t.Fatalf("upgrade barrier let commands through: %s, %s", got, next)
	}
	if _, err := p.DB.Exec("UPDATE node_commands SET expires_at=1 WHERE id=?", up); err != nil {
		t.Fatal(err)
	}
	p.Node.Sweep(t.Context())
	for _, want := range []string{stop, remove} {
		if got := conn.recv(); got.ID != want {
			t.Fatal(got)
		}
	}
	if got := status(p, up); got != "expired/expired" {
		t.Fatal(got)
	}
}

// 更换过期或失败时，待启用的凭证一并作废，旧凭证不受影响。
func TestFailedRotateRevokesPending(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	c := newNode(t, p, "a")
	conn := connect(t, p, c)
	p.Do("POST", "/nodes/"+c.nodeID+"/credential/rotate", nil, nil)
	e := conn.recv()
	secret := protocol.NewSecret()
	conn.send(protocol.TypeResult, e.ID, protocol.CredentialRotateResult{SecretSHA256: hashOf(t, secret)})
	conn.recv() // ack
	if _, err := p.DB.Exec(`UPDATE node_commands SET expires_at = 1`); err != nil {
		t.Fatal(err)
	}
	p.Node.Sweep(t.Context())
	if s := status(p, e.ID); s != "expired/expired" {
		t.Fatal(s)
	}
	if _, s := dial(t, p, "Bearer "+c.nodeID+"."+secret); s != 401 {
		t.Fatalf("待启用的凭证仍有效: %d", s)
	}
	connect(t, p, c)
}

func TestEnqueueRejects(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	c := newNode(t, p, "a")
	if _, err := p.Node.Enqueue(t.Context(), p.DB, c.nodeID, protocol.TypeLogsQuery, protocol.LogsQuery{}); err == nil {
		t.Error("日志命令不应持久化")
	}
	if _, err := p.Node.Enqueue(t.Context(), p.DB, "nod_x", protocol.TypeInstanceApply, apply("i", 1)); err == nil {
		t.Error("节点不存在")
	}
	big := apply("i", 1)
	big.Config = strings.Repeat("x", protocol.MaxMessageBytes)
	if _, err := p.Node.Enqueue(t.Context(), p.DB, c.nodeID, protocol.TypeInstanceApply, big); err == nil {
		t.Error("超过大小上限")
	}
}

// 对账在发送命令之前完成；对账失败会断开并在重连后重试。
func TestOnConnect(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	calls := 0
	var p *nodetest.Panel
	p = newPanel(t, func(m *node.Module) {
		m.OnConnect(func(ctx context.Context, nodeID string, h protocol.Hello) error {
			mu.Lock()
			defer mu.Unlock()
			calls++
			switch calls {
			case 1:
				return errors.New("暂时失败")
			case 2:
				panic("意外")
			}
			if !m.Online(nodeID) {
				t.Error("对账时应已在线")
			}
			_, err := m.Enqueue(ctx, p.DB, nodeID, protocol.TypeInstanceApply, apply(h.Instances[0].InstanceID, 5))
			return err
		})
	})
	c := newNode(t, p, "a")
	stale := enqueue(t, p, c.nodeID, protocol.TypeInstanceApply, apply("i1", 4))
	var e protocol.Envelope
	for i := range 3 {
		conn := open(t, p, c)
		h := hello()
		h.Instances = []protocol.InstanceReport{{InstanceID: "i1"}}
		conn.send(protocol.TypeHello, "", h)
		conn.recv() // welcome
		if i < 2 {
			conn.closed(1011)
			continue
		}
		e = conn.recv()
	}
	if v, err := protocol.Decode[protocol.InstanceApply](e); err != nil || v.Revision != 5 {
		t.Fatalf("应直接下发对账后的最新修订: %+v %v", v, err)
	}
	eventually(t, "旧修订作废", func() bool { return status(p, stale) == "expired/superseded" })
}

// 非核心模块对账失败或 panic 时，节点保持连接，其他模块照常对账。
func TestOptionalOnConnect(t *testing.T) {
	t.Parallel()
	var core atomic.Int32
	p := newPanel(t, func(m *node.Module) {
		m.OnConnect(node.Optional(func(context.Context, string, protocol.Hello) error { return errors.New("失败") }))
		m.OnConnect(node.Optional(func(context.Context, string, protocol.Hello) error { panic("意外") }))
		m.OnConnect(func(context.Context, string, protocol.Hello) error { core.Add(1); return nil })
	})
	c := newNode(t, p, "a")
	cmdID := enqueue(t, p, c.nodeID, protocol.TypeInstanceApply, apply("i", 1))
	if e := connect(t, p, c).recv(); e.ID != cmdID || core.Load() != 1 {
		t.Fatalf("%+v，核心对账 %d 次", e, core.Load())
	}
}

// 只有处理函数执行期间、来自当前连接的调用才能通过。
func TestWithCurrentConnection(t *testing.T) {
	t.Parallel()
	var p *nodetest.Panel
	var ran atomic.Int32
	var saved context.Context
	try := func(ctx context.Context, nodeID string) error {
		return p.Node.WithCurrentConnection(ctx, nodeID, func() error { ran.Add(1); return nil })
	}
	revoke := false
	p = newPanel(t, func(m *node.Module) {
		m.OnConnect(func(ctx context.Context, nodeID string, _ protocol.Hello) error {
			return m.WithCurrentConnection(ctx, nodeID, func() error { return try(ctx, nodeID) }) // 可以嵌套
		})
		m.Handle(protocol.TypeStatsBatch, func(ctx context.Context, nodeID string, _ protocol.Envelope) error {
			if revoke {
				if _, err := p.DB.Exec(`UPDATE node_credentials SET status = 'revoked', revoked_at = 1`); err != nil {
					t.Error(err)
				}
				return try(ctx, nodeID)
			}
			saved = ctx
			if try(ctx, "nod_other") == nil || try(context.Background(), nodeID) == nil {
				t.Error("其他节点或没有连接的调用应被拒绝")
			}
			return try(ctx, nodeID)
		})
	})
	c := newNode(t, p, "a")
	conn := connect(t, p, c)
	msgID := conn.send(protocol.TypeStatsBatch, "", protocol.StatsBatch{})
	if e := conn.recv(); e.Type != protocol.TypeAck || e.ReplyTo != msgID || ran.Load() != 2 {
		t.Fatalf("%+v，执行 %d 次", e, ran.Load())
	}
	if try(saved, c.nodeID) == nil {
		t.Error("处理函数返回后应拒绝")
	}
	revoke = true
	conn.send(protocol.TypeStatsBatch, "", protocol.StatsBatch{})
	conn.silent() // 凭证已失效：不执行，也不确认
	if ran.Load() != 2 {
		t.Fatalf("执行了 %d 次", ran.Load())
	}
}

// 处理期间新的连接不能登记，也不能开始对账。
func TestReplaceWaitsForCurrentConnection(t *testing.T) {
	t.Parallel()
	var connects atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(release) })
	defer letGo()
	p := newPanel(t, func(m *node.Module) {
		m.OnConnect(func(context.Context, string, protocol.Hello) error { connects.Add(1); return nil })
		m.Handle(protocol.TypeStatsBatch, func(ctx context.Context, nodeID string, _ protocol.Envelope) error {
			return m.WithCurrentConnection(ctx, nodeID, func() error {
				close(entered)
				<-release
				return m.WithCurrentConnection(ctx, nodeID, func() error { return nil }) // 仍是当前连接，否则不会确认
			})
		})
	})
	c := newNode(t, p, "a")
	old := connect(t, p, c)
	msgID := old.send(protocol.TypeStatsBatch, "", protocol.StatsBatch{})
	<-entered
	connect(t, p, c) // 已收到 welcome，但登记须等待
	time.Sleep(100 * time.Millisecond)
	if n := connects.Load(); n != 1 {
		t.Fatalf("处理期间已对账 %d 次", n)
	}
	letGo()
	if e := old.recv(); e.Type != protocol.TypeAck || e.ReplyTo != msgID {
		t.Fatalf("%+v", e)
	}
	old.closed(protocol.CloseReplaced)
	eventually(t, "新连接对账", func() bool { return connects.Load() == 2 })
}

func TestEvents(t *testing.T) {
	t.Parallel()
	var r results
	r.fail = 1
	p := newPanel(t, func(m *node.Module) { m.Handle(protocol.TypeEvent, r.handle) })
	c := newNode(t, p, "a")
	conn := connect(t, p, c)
	sub := p.Bus.Subscribe(64)
	defer sub.Close()
	e, _ := protocol.NewEnvelope(id.New(id.Event), protocol.TypeEvent, "", protocol.Event{InstanceID: "i1", Level: protocol.LevelError, Type: "instance.crashed",
		Message: "退出", Detail: map[string]string{"auth_token": "hunter2", "code": "1"}, OccurredAt: time.Now().Add(time.Hour)})
	conn.sendEnvelope(e) // 处理函数失败，不确认
	conn.sendEnvelope(e) // 重发后成功
	conn.sendEnvelope(e) // 确认丢失后的再次重发
	for range 2 {
		if a := conn.recv(); a.Type != protocol.TypeAck || a.ReplyTo != e.ID {
			t.Fatalf("%+v", a)
		}
	}
	bad := conn.send(protocol.TypeEvent, "", protocol.Event{Level: "fatal", Type: "x"})
	if a := conn.recv(); a.ReplyTo != bad {
		t.Fatal("无效事件也应确认，否则会一直重发")
	}
	if n := p.Count(`SELECT COUNT(*) FROM node_events WHERE type IN ('instance.crashed', 'x')`); n != 1 {
		t.Fatalf("事件数 %d", n)
	}
	var detail string
	if err := p.DB.QueryRow(`SELECT detail FROM node_events WHERE id = ?`, e.ID).Scan(&detail); err != nil || strings.Contains(detail, "hunter2") || !strings.Contains(detail, `"code":"1"`) {
		t.Fatalf("%s %v", detail, err)
	}
	published := 0
	for len(sub.C) > 0 {
		if ev := <-sub.C; ev.Topic == events.NodeEvent && ev.Data.(node.Event).ID == e.ID {
			published++
		}
	}
	if published != 1 {
		t.Fatalf("事件通知 %d 次", published)
	}
	recent, err := p.Node.RecentEvents(t.Context(), 1)
	if err != nil || len(recent) != 1 {
		t.Fatalf("%v %v", recent, err)
	}
	if all, err := p.Node.RecentEvents(t.Context(), 1000); err != nil || len(all) != 3 { // 接入、上线、崩溃
		t.Fatalf("%d %v", len(all), err)
	}
	var list struct {
		Total int
		Items []node.Event
	}
	p.Do("GET", "/events?instance_id=i1&level=error&from="+time.Now().Add(-time.Minute).UTC().Format(time.RFC3339), nil, &list)
	if list.Total != 1 || list.Items[0].NodeName != "a" || list.Items[0].OccurredAt.After(time.Now()) {
		t.Fatalf("%+v", list)
	}
	if p.Do("GET", "/events?to="+time.Now().Add(-time.Minute).UTC().Format(time.RFC3339), nil, &list); list.Total != 0 {
		t.Fatalf("%+v", list)
	}
	if s := p.Do("GET", "/events?from=x", nil, nil); s != 422 {
		t.Fatal(s)
	}

	// 样本只有处理成功才确认；没有处理函数时由 agent 保留。
	conn.send(protocol.TypeStatsBatch, "", protocol.StatsBatch{})
	conn.silent()
}

func TestRecordEvent(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	c := newNode(t, p, "a")
	e := protocol.Event{InstanceID: "i", Level: protocol.LevelWarning, Type: "instance.orphan", Message: "m"}
	if err := p.Node.RecordEvent(t.Context(), c.nodeID, e); err != nil {
		t.Fatal(err)
	}
	got, err := p.Node.RecentEvents(t.Context(), 1)
	if err != nil || got[0].Type != e.Type || got[0].InstanceID == nil || *got[0].InstanceID != "i" || time.Since(got[0].OccurredAt) > time.Minute {
		t.Fatalf("%+v %v", got, err)
	}
	// 同一毫秒内的事件按写入顺序排列。
	at := time.Now()
	for i := range 20 {
		if err := p.Node.RecordEvent(t.Context(), c.nodeID, protocol.Event{Level: protocol.LevelInfo, Type: "order", Message: fmt.Sprint(i), OccurredAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	got, err = p.Node.RecentEvents(t.Context(), 20)
	if err != nil {
		t.Fatal(err)
	}
	for i, e := range got {
		if e.Message != fmt.Sprint(19-i) {
			t.Fatalf("第 %d 条是 %s", i, e.Message)
		}
	}
	if p.Node.RecordEvent(t.Context(), "nod_x", e) == nil || p.Node.RecordEvent(t.Context(), c.nodeID, protocol.Event{Type: "x"}) == nil {
		t.Fatal("节点不存在或级别无效应报错")
	}
}

func TestEventRetention(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	c := newNode(t, p, "a")
	if _, err := p.DB.Exec(`UPDATE node_events SET occurred_at = ?`, time.Now().AddDate(0, 0, -10).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	p.Settings.Set(settings.Settings{EventRetentionDays: 30})
	p.Node.Sweep(t.Context())
	if countEvents(p, c.nodeID, "node.enrolled") != 1 {
		t.Fatal("过早清理")
	}
	p.Settings.Set(settings.Settings{EventRetentionDays: 7})
	p.Node.Sweep(t.Context())
	if countEvents(p, c.nodeID, "node.enrolled") != 0 {
		t.Fatal("没有清理")
	}
}

func TestCall(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	c := newNode(t, p, "a")
	code := func(err error) string {
		if e, ok := errors.AsType[*apierr.Error](err); ok {
			return e.Code
		}
		if e, ok := errors.AsType[*protocol.Error](err); ok {
			return string(e.Code)
		}
		return fmt.Sprint(err)
	}
	if _, err := p.Node.Call(t.Context(), c.nodeID, protocol.TypeLogsQuery, protocol.LogsQuery{}); code(err) != "node_offline" {
		t.Fatal(err)
	}
	conn := connect(t, p, c)
	if _, err := p.Node.Call(t.Context(), c.nodeID, protocol.TypeInstanceApply, apply("i", 1)); err == nil {
		t.Fatal("持久命令不能用 Call")
	}
	go func() {
		for i := range 2 {
			e := conn.recv()
			if i == 0 {
				conn.send(protocol.TypeResult, e.ID, protocol.LogsResult{NextCursor: "n"})
			} else {
				conn.sendEnvelope(protocol.Envelope{ID: "r", Type: protocol.TypeResult, ReplyTo: e.ID, Error: &protocol.Error{Code: protocol.ErrInstanceNotFound}})
			}
		}
		conn.recv() // 第三次不回复
	}()
	e, err := p.Node.Call(t.Context(), c.nodeID, protocol.TypeLogsQuery, protocol.LogsQuery{})
	if v, derr := protocol.Decode[protocol.LogsResult](e); err != nil || derr != nil || v.NextCursor != "n" {
		t.Fatal(e, err)
	}
	if _, err := p.Node.Call(t.Context(), c.nodeID, protocol.TypeLogsQuery, protocol.LogsQuery{}); code(err) != "instance_not_found" {
		t.Fatal(err)
	}
	if _, err := p.Node.Call(t.Context(), c.nodeID, protocol.TypeLogsQuery, protocol.LogsQuery{}); code(err) != "node_timeout" {
		t.Fatal(err)
	}
	if n := p.Count(`SELECT COUNT(*) FROM node_commands`); n != 0 {
		t.Fatal("一次性命令不应落库")
	}
}

func TestRotateRejects(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	c := newNode(t, p, "a")
	path := "/nodes/" + c.nodeID + "/credential/rotate"
	if s := p.Do("POST", path, nil, nil); s != 409 {
		t.Fatalf("离线: %d", s)
	}
	if s := p.Do("POST", "/nodes/nod_x/credential/rotate", nil, nil); s != 404 {
		t.Fatalf("不存在: %d", s)
	}
	conn := connect(t, p, c)
	for range 2 { // 重复点击只产生一条命令
		if s := p.Do("POST", path, nil, nil); s != 202 {
			t.Fatal(s)
		}
	}
	if n := p.Count(`SELECT COUNT(*) FROM node_commands`); n != 1 {
		t.Fatalf("命令数 %d", n)
	}
	e := conn.recv()
	conn.send(protocol.TypeResult, e.ID, json.RawMessage(`{"secret_sha256":"xyz"}`))
	eventually(t, "更换失败", func() bool { return status(p, e.ID) == "failed/invalid" })
	eventually(t, "失败事件", func() bool { return countEvents(p, c.nodeID, "node.credential_rotate_failed") == 1 })
	if !p.Node.Online(c.nodeID) {
		t.Fatal("失败时旧凭证应继续有效")
	}

	// 更换到一半被吊销：旧的、新的都不能再用。
	p.Do("POST", path, nil, nil)
	e = conn.recv()
	secret := protocol.NewSecret()
	msgID := conn.send(protocol.TypeResult, e.ID, protocol.CredentialRotateResult{SecretSHA256: hashOf(t, secret)})
	if a := conn.recv(); a.Type != protocol.TypeAck || a.ReplyTo != msgID {
		t.Fatalf("%+v", a)
	}
	p.Do("POST", "/nodes/"+c.nodeID+"/credential/revoke", nil, nil)
	for _, s := range []string{c.secret, secret} {
		if _, status := dial(t, p, "Bearer "+c.nodeID+"."+s); status != 401 {
			t.Fatalf("吊销后仍可连接: %d", status)
		}
	}
}

// once 返回只在第一次调用时执行 f 的函数。与 sync.Once 不同，f 执行期间的其他调用不等待。
func once(f func()) func() {
	var called atomic.Bool
	return func() {
		if called.CompareAndSwap(false, true) {
			f()
		}
	}
}

// 旧连接的结果已开始处理时，节点恰好重新接入：结果不得影响新的接入。
func TestResultCrossesReEnroll(t *testing.T) {
	t.Parallel()
	for name, rotate := range map[string]bool{"普通命令": false, "更换凭证": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var p *nodetest.Panel
			var old credential
			var cmdID string
			secret := protocol.NewSecret()
			crossed := make(chan struct{})
			p = newPanel(t, func(m *node.Module) {
				m.BeforeAccept(once(func() {
					defer close(crossed)
					if s, out := enroll(t, p, p.Code("", old.nodeID), hashOf(t, secret)); s != 200 {
						t.Errorf("%d %+v", s, out)
					}
					// 重新接入会结束未完成的更换；恢复它，以单独检验对来源凭证的核对。
					if _, err := p.DB.Exec(`UPDATE node_commands SET status = 'sent', error_code = '', finished_at = NULL WHERE id = ?`, cmdID); err != nil {
						t.Error(err)
					}
				}))
			})
			old = newNode(t, p, "a")
			conn := connect(t, p, old)
			if rotate {
				cmdID = enqueue(t, p, old.nodeID, protocol.TypeCredentialRotate, protocol.CredentialRotate{})
				conn.recv()
				conn.send(protocol.TypeResult, cmdID, protocol.CredentialRotateResult{SecretSHA256: hashOf(t, protocol.NewSecret())})
			} else {
				cmdID = enqueue(t, p, old.nodeID, protocol.TypeInstanceControl, protocol.InstanceControl{InstanceID: "i", Action: protocol.ActionStop})
				conn.recv()
				conn.send(protocol.TypeResult, cmdID, protocol.InstanceReport{InstanceID: "i"})
			}
			<-crossed
			fresh := connect(t, p, credential{old.nodeID, secret}) // 登记须等旧结果处理完，因此之后的状态已确定
			if s := status(p, cmdID); s != "sent" {
				t.Fatalf("旧连接的结果被接受: %s", s)
			}
			if active, pending := p.Count(`SELECT COUNT(*) FROM node_credentials WHERE status = 'active'`), p.Count(`SELECT COUNT(*) FROM node_credentials WHERE status = 'pending'`); active != 1 || pending != 0 {
				t.Fatalf("有效凭证 %d，待启用 %d", active, pending)
			}
			if e := fresh.recv(); e.ID != cmdID {
				t.Fatalf("应重发给新的接入: %+v", e)
			}
		})
	}
}

// 更换命令已在处理期间结束时，迟到的结果不得再留下待启用的凭证。
func TestRotateResultAfterCommandClosed(t *testing.T) {
	t.Parallel()
	var p *nodetest.Panel
	crossed := make(chan struct{})
	p = newPanel(t, func(m *node.Module) {
		m.BeforeAccept(once(func() {
			defer close(crossed)
			if _, err := p.DB.Exec(`UPDATE node_commands SET status = 'expired', finished_at = 1`); err != nil {
				t.Error(err)
			}
		}))
	})
	c := newNode(t, p, "a")
	conn := connect(t, p, c)
	cmdID := enqueue(t, p, c.nodeID, protocol.TypeCredentialRotate, protocol.CredentialRotate{})
	conn.recv()
	conn.send(protocol.TypeResult, cmdID, protocol.CredentialRotateResult{SecretSHA256: hashOf(t, protocol.NewSecret())})
	<-crossed
	sync := conn.send(protocol.TypeEvent, "", protocol.Event{Level: protocol.LevelInfo, Type: "sync"})
	if e := conn.recv(); e.ReplyTo != sync {
		t.Fatalf("不应确认: %+v", e)
	}
	if n := p.Count(`SELECT COUNT(*) FROM node_credentials`); n != 1 {
		t.Fatalf("凭证数 %d", n)
	}
}

// 同一次更换返回了另一个哈希：视为失败，两个新密钥都作废，旧凭证继续有效。
func TestRotateHashChanged(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	c := newNode(t, p, "a")
	conn := connect(t, p, c)
	cmdID := enqueue(t, p, c.nodeID, protocol.TypeCredentialRotate, protocol.CredentialRotate{})
	conn.recv()
	secrets := []string{protocol.NewSecret(), protocol.NewSecret()}
	conn.send(protocol.TypeResult, cmdID, protocol.CredentialRotateResult{SecretSHA256: hashOf(t, secrets[0])})
	conn.recv() // ack
	conn.send(protocol.TypeResult, cmdID, protocol.CredentialRotateResult{SecretSHA256: hashOf(t, secrets[1])})
	eventually(t, "更换失败", func() bool { return status(p, cmdID) == "failed/invalid" })
	for _, s := range secrets {
		if _, code := dial(t, p, "Bearer "+c.nodeID+"."+s); code != 401 {
			t.Fatalf("新密钥仍有效: %d", code)
		}
	}
	connect(t, p, c)
}

// 新连接要等旧连接正在处理的消息完成后才登记，两代连接的处理不会交错。
func TestReplaceWaitsForInFlight(t *testing.T) {
	t.Parallel()
	var p *nodetest.Panel
	var c credential
	var early int
	crossed := make(chan struct{})
	p = newPanel(t, func(m *node.Module) {
		m.BeforeAccept(once(func() {
			defer close(crossed)
			second := open(t, p, c)
			second.send(protocol.TypeHello, "", hello())
			second.recv() // welcome
			time.Sleep(200 * time.Millisecond)
			early = countEvents(p, c.nodeID, "node.online")
		}))
	})
	c = newNode(t, p, "a")
	first := connect(t, p, c)
	eventually(t, "首次上线", func() bool { return countEvents(p, c.nodeID, "node.online") == 1 })
	cmdID := enqueue(t, p, c.nodeID, protocol.TypeInstanceControl, protocol.InstanceControl{InstanceID: "i", Action: protocol.ActionStop})
	first.recv()
	first.send(protocol.TypeResult, cmdID, protocol.InstanceReport{InstanceID: "i"})
	<-crossed
	if early != 1 {
		t.Fatal("旧连接的消息处理完之前，新连接已登记")
	}
	eventually(t, "新连接上线", func() bool { return countEvents(p, c.nodeID, "node.online") == 2 })
	if s := status(p, cmdID); s != "succeeded" {
		t.Fatalf("取代之前已在处理的结果应生效: %s", s)
	}
}

// 取出命令之后、发送之前到期或结束的命令不得发出，也不影响后面的命令。
func TestCommandsRecheckedBeforeSend(t *testing.T) {
	t.Parallel()
	var p *nodetest.Panel
	var late, done string
	p = newPanel(t, func(m *node.Module) {
		m.BeforeSend(once(func() {
			if _, err := p.DB.Exec(`UPDATE node_commands SET status = 'failed', finished_at = 1 WHERE id = ?`, done); err != nil {
				t.Error(err)
			}
			time.Sleep(1100 * time.Millisecond)
		}))
	})
	c := newNode(t, p, "a")
	restart := protocol.InstanceControl{InstanceID: "i1", Action: protocol.ActionRestart}
	late = enqueue(t, p, c.nodeID, protocol.TypeInstanceControl, restart)
	done = enqueue(t, p, c.nodeID, protocol.TypeInstanceControl, restart)
	next := enqueue(t, p, c.nodeID, protocol.TypeInstanceControl, restart)
	if _, err := p.DB.Exec(`UPDATE node_commands SET expires_at = ? WHERE id = ?`, time.Now().Add(time.Second).UnixMilli(), late); err != nil {
		t.Fatal(err)
	}
	conn := connect(t, p, c)
	e := conn.recv()
	if e.ID != next {
		t.Fatalf("发出了已到期或已结束的命令: %+v", e)
	}
	if ttl := time.Duration(e.TTLMillis) * time.Millisecond; ttl <= 9*time.Minute || ttl > 10*time.Minute {
		t.Fatalf("剩余有效期 %v", ttl)
	}
	if s := status(p, late); s != "expired/expired" {
		t.Fatal(s)
	}
	// agent 报告过期时，按过期而不是失败记录。
	conn.sendEnvelope(protocol.Envelope{ID: id.New("res"), Type: protocol.TypeResult, ReplyTo: next, Error: &protocol.Error{Code: protocol.ErrExpired}})
	eventually(t, "记为过期", func() bool { return status(p, next) == "expired/expired" })
}

// 一条命令无法解密不影响其他命令；超过一批的命令依次全部发送。
func TestSendInBatches(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	c := newNode(t, p, "a")
	var ids []string
	for range 70 {
		ids = append(ids, enqueue(t, p, c.nodeID, protocol.TypeInstanceControl, protocol.InstanceControl{InstanceID: "i1", Action: protocol.ActionStop}))
	}
	if _, err := p.DB.Exec(`UPDATE node_commands SET payload_enc = x'00' WHERE id = ?`, ids[0]); err != nil {
		t.Fatal(err)
	}
	conn := connect(t, p, c)
	for _, want := range ids[1:] {
		if e := conn.recv(); e.ID != want {
			t.Fatalf("顺序不符: %s，应为 %s", e.ID, want)
		}
	}
	if s := status(p, ids[0]); s != "failed/internal" {
		t.Fatal(s)
	}
}

// 处理跟不上时断开连接，而不是无限占用内存或让读循环停住。
func TestInboundLimit(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ count, size int }{"条数": {1100, 1}, "字节数": {30, 100 << 10}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPanel(t, func(m *node.Module) {
				m.SetInboundBytes(1 << 20) // 条数一例不会触及
				m.Handle(protocol.TypeEvent, func(ctx context.Context, _ string, _ protocol.Envelope) error {
					<-ctx.Done()
					return ctx.Err()
				})
			})
			conn := connect(t, p, newNode(t, p, "a"))
			e, _ := protocol.NewEnvelope("m", protocol.TypeEvent, "", protocol.Event{Level: protocol.LevelInfo, Type: "x", Message: strings.Repeat("x", tc.size)})
			raw, _ := json.Marshal(e)
			go func() {
				for range tc.count {
					if conn.ws.Write(t.Context(), websocket.MessageText, raw) != nil {
						return
					}
				}
			}()
			conn.closed(websocket.StatusTryAgainLater)
		})
	}
}

func TestLastSeenNeverGoesBack(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	c := newNode(t, p, "a")
	conn := connect(t, p, c)
	later := time.Now().Add(time.Hour).UnixMilli()
	if _, err := p.DB.Exec(`UPDATE nodes SET last_seen_at = ?`, later); err != nil {
		t.Fatal(err)
	}
	conn.ws.CloseNow()
	eventually(t, "记录离线", func() bool { return countEvents(p, c.nodeID, "node.offline") == 1 })
	if n := p.Count(`SELECT last_seen_at FROM nodes`); int64(n) != later {
		t.Fatalf("%d", n)
	}
}

// control、remove、upgrade 是合并屏障：前后的 apply 都要发送；没有屏障时才取代。
func TestSupersedeStopsAtBarrier(t *testing.T) {
	t.Parallel()
	for name, barrier := range map[string]struct {
		typ     protocol.Type
		payload any
	}{
		"control": {protocol.TypeInstanceControl, protocol.InstanceControl{InstanceID: "i1", Action: protocol.ActionRestart}},
		"remove":  {protocol.TypeInstanceRemove, protocol.InstanceRemove{InstanceID: "i1"}},
		"upgrade": {protocol.TypeInstanceUpgrade, protocol.InstanceUpgrade{Apply: apply("i1", 2)}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPanel(t, nil)
			c := newNode(t, p, "a")
			before := enqueue(t, p, c.nodeID, protocol.TypeInstanceApply, apply("i1", 1))
			middle := enqueue(t, p, c.nodeID, barrier.typ, barrier.payload)
			replaced := enqueue(t, p, c.nodeID, protocol.TypeInstanceApply, apply("i1", 3))
			after := enqueue(t, p, c.nodeID, protocol.TypeInstanceApply, apply("i1", 4))
			conn := open(t, p, c)
			h := hello()
			h.Capabilities = append(h.Capabilities, protocol.CapUpgrade)
			conn.send(protocol.TypeHello, "", h)
			conn.recv() // welcome
			for _, want := range []string{before, middle, after} {
				e := conn.recv()
				if e.ID != want {
					t.Fatalf("顺序不符: %+v", e)
				}
				if e.Type == protocol.TypeInstanceUpgrade {
					conn.send(protocol.TypeResult, e.ID, protocol.ApplyResult{})
				}
			}
			eventually(t, "屏障之后的旧修订被取代", func() bool { return status(p, replaced) == "expired/superseded" })
		})
	}
}

// 更换命令已结束或过期时，待启用的凭证不得生效：只作废它自己，旧凭证和其他命令不受影响。
func TestPendingNeedsOpenRotation(t *testing.T) {
	t.Parallel()
	for name, spoil := range map[string]string{
		"命令已结束": `UPDATE node_commands SET status = 'failed', finished_at = 1 WHERE id = ?`,
		"命令已过期": `UPDATE node_commands SET expires_at = 1 WHERE id = ?`,
		"另一次更换": `UPDATE node_credentials SET rotation_id = 'cmd_other' WHERE status = 'pending' AND ? <> ''`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPanel(t, nil)
			c := newNode(t, p, "a")
			conn := connect(t, p, c)
			cmdID := enqueue(t, p, c.nodeID, protocol.TypeCredentialRotate, protocol.CredentialRotate{})
			conn.recv()
			next := credential{c.nodeID, protocol.NewSecret()}
			conn.send(protocol.TypeResult, cmdID, protocol.CredentialRotateResult{SecretSHA256: hashOf(t, next.secret)})
			conn.recv() // ack
			if n := p.Count(`SELECT COUNT(*) FROM node_credentials WHERE status = 'pending' AND rotation_id = ?`, cmdID); n != 1 {
				t.Fatal("待启用凭证应记录命令 ID")
			}
			if _, err := p.DB.Exec(spoil, cmdID); err != nil {
				t.Fatal(err)
			}
			before := status(p, cmdID)
			bad := open(t, p, next)
			bad.send(protocol.TypeHello, "", hello())
			bad.closed(protocol.CloseCredentialRevoked)
			if _, code := dial(t, p, "Bearer "+next.String()); code != 401 {
				t.Fatalf("待启用凭证应已作废: %d", code)
			}
			if s := status(p, cmdID); s != before {
				t.Fatalf("命令状态由 %s 变为 %s", before, s)
			}
			msgID := conn.send(protocol.TypeEvent, "", protocol.Event{Level: protocol.LevelInfo, Type: "x"})
			if e := conn.recv(); e.ReplyTo != msgID {
				t.Fatalf("旧连接应继续有效: %+v", e)
			}
			connect(t, p, c)
		})
	}
}

func TestRevokeNode(t *testing.T) {
	t.Parallel()
	var r results
	p := newPanel(t, func(m *node.Module) { m.Handle(protocol.TypeResult, r.handle) })
	c, other := newNode(t, p, "a"), newNode(t, p, "b")
	conn := connect(t, p, c)
	stop := protocol.InstanceControl{InstanceID: "i1", Action: protocol.ActionStop}
	sent := enqueue(t, p, c.nodeID, protocol.TypeInstanceControl, stop)
	conn.recv()
	unrelated := enqueue(t, p, other.nodeID, protocol.TypeInstanceControl, stop)

	// 回滚后一切照旧。
	boom := errors.New("回滚")
	if err := p.DB.Tx(t.Context(), func(tx *sql.Tx) error {
		if _, err := p.Node.RevokeNode(t.Context(), tx, c.nodeID); err != nil {
			return err
		}
		return boom
	}); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	conn = connect(t, p, c) // 连接会中断一次，凭证与命令不变
	if e := conn.recv(); e.ID != sent {
		t.Fatalf("回滚后应重发原命令: %+v", e)
	}

	var queued string
	var after func()
	if err := p.DB.Tx(t.Context(), func(tx *sql.Tx) (err error) {
		if queued, err = p.Node.Enqueue(t.Context(), tx, c.nodeID, protocol.TypeInstanceApply, apply("i1", 1)); err != nil {
			return err
		}
		after, err = p.Node.RevokeNode(t.Context(), tx, c.nodeID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	after()
	if p.Node.Online(c.nodeID) {
		t.Fatal("after 返回后仍在线")
	}
	if e, err := conn.read(5 * time.Second); err == nil {
		t.Fatalf("不应再发送命令: %+v", e)
	}
	if _, code := dial(t, p, "Bearer "+c.String()); code != 401 {
		t.Fatalf("凭证仍有效: %d", code)
	}
	for _, cmdID := range []string{sent, queued} {
		if s := status(p, cmdID); s != "expired/expired" {
			t.Errorf("%s", s)
		}
	}
	p.Node.Sweep(t.Context())
	if got := r.list(); len(got) != 0 {
		t.Fatalf("不应交付结果: %+v", got)
	}

	// 重新接入后，解除之前的命令不会重发。
	secret := protocol.NewSecret()
	if s, _ := enroll(t, p, p.Code("", c.nodeID), hashOf(t, secret)); s != 200 {
		t.Fatal(s)
	}
	connect(t, p, credential{c.nodeID, secret}).silent()
	if s := status(p, unrelated); s != "pending" {
		t.Fatalf("影响了其他节点: %s", s)
	}
	if _, err := p.Node.RevokeNode(t.Context(), p.DB, "nod_x"); err == nil {
		t.Fatal("节点不存在应报错")
	}
}

func TestBufferedReplyRejectedAfterTakeover(t *testing.T) {
	t.Parallel()
	buffered, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	p := newPanel(t, func(m *node.Module) {
		m.BeforeCallCheck(func() { close(buffered); <-release })
	})
	defer resume()
	cred := newNode(t, p, "buffered")
	old := connect(t, p, cred)
	result := make(chan error, 1)
	go func() {
		_, err := p.Node.Call(t.Context(), cred.nodeID, protocol.TypeLogsQuery, protocol.LogsQuery{})
		result <- err
	}()
	e := old.recv()
	old.send(protocol.TypeResult, e.ID, struct{}{})
	awaitSignal(t, buffered, "旧响应已进入缓冲，Call 已取出")
	fresh := connect(t, p, cred)
	msg := fresh.send(protocol.TypeEvent, "", protocol.Event{Type: "test.takeover", Level: protocol.LevelInfo})
	if e := fresh.recv(); e.Type != protocol.TypeAck || e.ReplyTo != msg {
		t.Fatalf("新连接未接管：%+v", e)
	}
	resume()
	select {
	case err := <-result:
		if e, ok := errors.AsType[*apierr.Error](err); !ok || e.Code != "node_offline" {
			t.Fatalf("被取代连接的结果应被拒绝：%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Call 未返回")
	}
}

func TestHandlerTimeoutAllowsReregistration(t *testing.T) {
	t.Parallel()
	entered, timedOut, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	var first sync.Once
	p := newPanel(t, func(m *node.Module) {
		m.SetHandlerTimeout(100 * time.Millisecond)
		m.Handle(protocol.TypeStatsBatch, func(ctx context.Context, _ string, _ protocol.Envelope) error {
			first.Do(func() {
				close(entered)
				select {
				case <-ctx.Done():
					if errors.Is(ctx.Err(), context.DeadlineExceeded) {
						close(timedOut)
					}
				case <-release: // 失败路径也能退出，不拖住清理
				}
			})
			return ctx.Err()
		})
	})
	defer resume()
	cred := newNode(t, p, "timeout")
	old := connect(t, p, cred)
	old.send(protocol.TypeStatsBatch, "", protocol.StatsBatch{})
	awaitSignal(t, entered, "处理函数开始")
	awaitSignal(t, timedOut, "仍在线的旧连接的处理函数收到总时限")
	fresh := connect(t, p, cred)
	msg := fresh.send(protocol.TypeStatsBatch, "", protocol.StatsBatch{})
	if e := fresh.recv(); e.Type != protocol.TypeAck || e.ReplyTo != msg {
		t.Fatalf("超时后新连接未能登记并处理请求：%+v", e)
	}
}

func TestShutdownBoundWithUnresponsiveHandler(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	p := newPanel(t, func(m *node.Module) {
		m.SetShutdownTimeout(100 * time.Millisecond)
		m.Handle(protocol.TypeStatsBatch, func(context.Context, string, protocol.Envelope) error {
			close(entered)
			<-release
			return nil
		})
	})
	defer resume()
	cred := newNode(t, p, "shutdown")
	old := connect(t, p, cred)
	old.send(protocol.TypeStatsBatch, "", protocol.StatsBatch{})
	awaitSignal(t, entered, "处理函数开始")
	waiting := open(t, p, cred)
	waiting.send(protocol.TypeHello, "", hello())
	if e := waiting.recv(); e.Type != protocol.TypeWelcome {
		t.Fatal(e)
	}
	done := make(chan struct{})
	go func() { p.Stop(); close(done) }()
	waiting.closed(websocket.StatusGoingAway)
	awaitSignal(t, done, "处理函数未返回时面板仍能停止")
}

func TestUpgradeCommandExpiresInOneHour(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	cred := newNode(t, p, "upgrade")
	cmd := enqueue(t, p, cred.nodeID, protocol.TypeInstanceUpgrade, protocol.InstanceUpgrade{})
	var ttl int64
	if err := p.DB.QueryRow(`SELECT expires_at - created_at FROM node_commands WHERE id = ?`, cmd).Scan(&ttl); err != nil {
		t.Fatal(err)
	}
	if ttl != time.Hour.Milliseconds() {
		t.Fatalf("instance.upgrade 有效期 %d ms，应为一小时", ttl)
	}
}

func TestReadyForDeployWaitsForHelloReconciliation(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}), make(chan struct{})
	allow := sync.OnceFunc(func() { close(release) })
	defer allow()
	p := newPanel(t, func(n *node.Module) {
		n.OnConnect(func(ctx context.Context, _ string, _ protocol.Hello) error {
			close(entered)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	})
	c := newNode(t, p, "deploy-ready")
	conn := open(t, p, c)
	conn.send(protocol.TypeHello, "", hello())
	conn.recv()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("hello reconciliation did not start")
	}
	if !p.Node.Online(c.nodeID) || p.Node.ReadyForDeploy(c.nodeID) {
		t.Fatal("connected node looked ready before reconciliation committed")
	}
	allow()
	for end := time.Now().Add(5 * time.Second); !p.Node.ReadyForDeploy(c.nodeID); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("node did not become ready after reconciliation")
		}
	}
}
