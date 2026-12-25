package node_test

import (
	"context"
	"database/sql"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/node/nodetest"
)

// business 模拟业务模块：处理消息时写入自己的表。
type business struct {
	p       *nodetest.Panel
	entered chan struct{}
	exited  atomic.Bool
	block   func(ctx context.Context) // 仅第一次调用时阻塞
	inTx    bool                      // 在事务中、写入之后阻塞，否则在事务开始之前
	first   sync.Once
	done    chan struct{} // 第一次调用结束
}

func (b *business) handle(ctx context.Context, _ string, e protocol.Envelope) error {
	wait, finish := func() {}, func() {}
	b.first.Do(func() {
		wait = func() { close(b.entered); b.block(ctx) }
		finish = func() { b.exited.Store(true); close(b.done) }
	})
	defer finish()
	if !b.inTx {
		wait()
	}
	return b.p.DB.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO biz (id) VALUES (?)`, e.ID); err != nil {
			return err
		}
		if b.inTx {
			wait()
		}
		return nil
	})
}

func newBusiness(t *testing.T, typ protocol.Type, setup func(*node.Module)) *business {
	t.Helper()
	b := &business{entered: make(chan struct{}), done: make(chan struct{})}
	b.p = newPanel(t, func(m *node.Module) {
		m.Handle(typ, b.handle)
		if setup != nil {
			setup(m)
		}
	})
	if _, err := b.p.DB.Exec(`CREATE TABLE biz (id TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	return b
}

func (b *business) written() int { return b.p.Count(`SELECT COUNT(*) FROM biz`) }

// 处理函数执行期间凭证失效：旧连接的业务写入不得落地，命令由新的接入重新执行，且只生效一次。
func TestRevokedConnectionCannotWrite(t *testing.T) {
	t.Parallel()
	const cancelled, stuck, inTx = "等待取消", "不理会取消", "事务进行中"
	for _, op := range []string{"吊销", "重新接入", "删除节点", "解除管理"} {
		for _, how := range []string{cancelled, stuck, inTx} {
			if op == "解除管理" && how == inTx {
				continue // 双方都要写锁，解除管理的事务只能在它提交之后开始
			}
			t.Run(op+"/"+how, func(t *testing.T) {
				t.Parallel()
				release := make(chan struct{})
				letGo := sync.OnceFunc(func() { close(release) })
				defer letGo()
				b := newBusiness(t, protocol.TypeResult, func(m *node.Module) {
					if how != stuck {
						m.SetFence(20 * time.Second) // 不应靠超时才继续
					}
				})
				b.inTx = how == inTx
				b.block = func(ctx context.Context) {
					if how == stuck {
						<-release
						return
					}
					select {
					case <-ctx.Done():
					case <-release:
					}
					time.Sleep(50 * time.Millisecond) // 变更须等到处理函数退出
				}
				p := b.p
				old := newNode(t, p, "a")
				secret, code := protocol.NewSecret(), ""
				if op == "重新接入" {
					code = p.Code("", old.nodeID)
				}
				conn := connect(t, p, old)
				cmdID := enqueue(t, p, old.nodeID, protocol.TypeInstanceControl, protocol.InstanceControl{InstanceID: "i", Action: protocol.ActionStop})
				conn.recv()
				conn.send(protocol.TypeResult, cmdID, protocol.InstanceReport{InstanceID: "i"})
				<-b.entered

				start := time.Now()
				switch op {
				case "吊销":
					if s := p.Do("POST", "/nodes/"+old.nodeID+"/credential/revoke", nil, nil); s != http.StatusNoContent {
						t.Fatal(s)
					}
				case "重新接入":
					if s, out := enroll(t, p, code, hashOf(t, secret)); s != http.StatusOK {
						t.Fatalf("%d %+v", s, out)
					}
				case "删除节点":
					if s := p.Do("DELETE", "/nodes/"+old.nodeID, nil, nil); s != http.StatusNoContent {
						t.Fatal(s)
					}
				case "解除管理":
					if err := p.DB.Tx(t.Context(), func(tx *sql.Tx) error {
						_, err := p.Node.RevokeNode(t.Context(), tx, old.nodeID) // 不调用 after，相当于它被延后
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
				if d := time.Since(start); d > 3*time.Second {
					t.Fatalf("被处理函数挡住 %v", d)
				}
				if how != stuck && op != "解除管理" && !b.exited.Load() {
					t.Error("应等处理函数退出后才提交变更")
				}
				letGo()
				<-b.done
				if n := b.written(); n != 0 {
					t.Fatalf("失效连接写入了 %d 条", n)
				}
				if op != "重新接入" {
					return
				}
				if s := status(p, cmdID); s != "sent" {
					t.Fatalf("命令应保持未结束: %s", s)
				}
				fresh := connect(t, p, credential{old.nodeID, secret})
				if e := fresh.recv(); e.ID != cmdID {
					t.Fatalf("应重发给新的接入: %+v", e)
				}
				fresh.send(protocol.TypeResult, cmdID, protocol.InstanceReport{InstanceID: "i"})
				eventually(t, "命令完成", func() bool { return status(p, cmdID) == "succeeded" })
				if n := b.written(); n != 1 {
					t.Fatalf("写入 %d 条", n)
				}
			})
		}
	}
}

// 启用新凭证会作废旧凭证：旧连接正在处理的消息同样不得落地。
func TestActivationStopsOldConnection(t *testing.T) {
	t.Parallel()
	b := newBusiness(t, protocol.TypeStatsBatch, nil)
	b.block = func(ctx context.Context) { <-ctx.Done(); time.Sleep(50 * time.Millisecond) }
	p := b.p
	c := newNode(t, p, "a")
	conn := connect(t, p, c)
	cmdID := enqueue(t, p, c.nodeID, protocol.TypeCredentialRotate, protocol.CredentialRotate{})
	conn.recv()
	secret := protocol.NewSecret()
	conn.send(protocol.TypeResult, cmdID, protocol.CredentialRotateResult{SecretSHA256: hashOf(t, secret)})
	conn.recv() // 确认
	conn.send(protocol.TypeStatsBatch, "", protocol.StatsBatch{})
	<-b.entered
	fresh := open(t, p, credential{c.nodeID, secret})
	fresh.send(protocol.TypeHello, "", hello())
	if e := fresh.recv(); e.Type != protocol.TypeWelcome || !b.exited.Load() {
		t.Fatalf("应等旧连接的处理函数退出后才启用: %+v", e)
	}
	if n := b.written(); n != 0 {
		t.Fatalf("旧连接写入了 %d 条", n)
	}
	if s := status(p, cmdID); s != "succeeded" {
		t.Fatal(s)
	}
}

// 提交后的回调延后到节点重新接入并上线之后：不得影响新的连接。
func TestLateRevokeKeepsNewConnection(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	old := newNode(t, p, "a")
	connect(t, p, old)
	var after func()
	if err := p.DB.Tx(t.Context(), func(tx *sql.Tx) (err error) {
		after, err = p.Node.RevokeNode(t.Context(), tx, old.nodeID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	secret := protocol.NewSecret()
	if s, _ := enroll(t, p, p.Code("", old.nodeID), hashOf(t, secret)); s != http.StatusOK {
		t.Fatal(s)
	}
	eventually(t, "旧连接移除", func() bool { return !p.Node.Online(old.nodeID) })
	fresh := connect(t, p, credential{old.nodeID, secret})
	after()
	msgID := fresh.send(protocol.TypeEvent, "", protocol.Event{Level: protocol.LevelInfo, Type: "x"})
	if e := fresh.recv(); e.Type != protocol.TypeAck || e.ReplyTo != msgID || !p.Node.Online(old.nodeID) {
		t.Fatalf("新连接受到影响: %+v", e)
	}
}

// 解除管理的事务进行期间，已通过握手的连接不得登记：那时它还看不到凭证已失效。
func TestRegisterWaitsForRevokeNode(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(release) })
	p := newPanel(t, func(m *node.Module) { m.BeforeRegister(func() { close(entered); <-release }) })
	defer letGo()
	c := newNode(t, p, "a")
	conn := open(t, p, c)
	conn.send(protocol.TypeHello, "", hello())
	<-entered
	if err := p.DB.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := p.Node.RevokeNode(t.Context(), tx, c.nodeID)
		letGo()
		time.Sleep(100 * time.Millisecond)
		if p.Node.Online(c.nodeID) {
			t.Error("事务进行期间登记了连接")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	conn.closed(protocol.CloseCredentialRevoked)
	if countEvents(p, c.nodeID, "node.online") != 0 {
		t.Error("不应视为上线")
	}
}

func revokeDirectly(t *testing.T, p *nodetest.Panel) {
	if _, err := p.DB.Exec(`UPDATE node_credentials SET status = 'revoked', revoked_at = 1`); err != nil {
		t.Error(err)
	}
}

// 凭证在事件写库之前失效：事件不保存，也不确认。
func TestRevokedEventNotSaved(t *testing.T) {
	t.Parallel()
	var p *nodetest.Panel
	p = newPanel(t, func(m *node.Module) { m.BeforeAccept(func() { revokeDirectly(t, p) }) })
	c := newNode(t, p, "a")
	conn := connect(t, p, c)
	conn.send(protocol.TypeEvent, "", protocol.Event{Level: protocol.LevelInfo, Type: "x"})
	conn.silent()
	if n := countEvents(p, c.nodeID, "x"); n != 0 {
		t.Fatalf("保存了 %d 条", n)
	}
}

// 凭证已失效、连接还没有断开时，一次性命令的响应不得返回给调用方。
func TestRevokedReplyRejected(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	c := newNode(t, p, "a")
	conn := connect(t, p, c)
	result := make(chan error, 1)
	go func() {
		_, err := p.Node.Call(context.Background(), c.nodeID, protocol.TypeLogsQuery, protocol.LogsQuery{})
		result <- err
	}()
	e := conn.recv()
	revokeDirectly(t, p)
	start := time.Now()
	conn.send(protocol.TypeResult, e.ID, struct{}{})
	if err := <-result; err == nil || time.Since(start) > 300*time.Millisecond {
		t.Fatalf("应立即拒绝: %v（%v）", err, time.Since(start))
	}
}
