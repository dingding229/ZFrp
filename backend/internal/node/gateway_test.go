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
	"testing"
	"time"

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
	if e := conn.recv(); e.ID != held {
		t.Fatalf("升级结束后应发送 apply: %+v", e)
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
