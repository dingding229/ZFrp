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

func awaitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("超时：%s", what)
	}
}

// A 占锁，变更等待超时；B 用同一旧凭证登记并收到命令，在尝试业务写入前暂停。
// 变更提交后、发送关闭码之前，B 必须已经被取消，不能再写入自己的表。
func TestOldCredentialCannotWriteAfterFenceTimeout(t *testing.T) {
	for _, op := range []string{"revoke", "reenroll", "activate", "delete"} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			aEntered, aRelease := make(chan struct{}), make(chan struct{})
			bEntered, bRelease := make(chan struct{}), make(chan struct{})
			timedOut, beginTx := make(chan struct{}), make(chan struct{})
			committed, disconnect := make(chan struct{}), make(chan struct{})
			resumeA, resumeB := sync.OnceFunc(func() { close(aRelease) }), sync.OnceFunc(func() { close(bRelease) })
			resumeTx, resumeDisconnect := sync.OnceFunc(func() { close(beginTx) }), sync.OnceFunc(func() { close(disconnect) })
			wrote := make(chan error, 1)
			var p *nodetest.Panel
			p = newPanel(t, func(m *node.Module) {
				m.AfterFenceTimeout(func() { close(timedOut); <-beginTx })
				m.BeforeDisconnect(func() { close(committed); <-disconnect })
				m.Handle(protocol.TypeStatsBatch, func(context.Context, string, protocol.Envelope) error {
					close(aEntered)
					<-aRelease
					return nil
				})
				m.Handle(protocol.TypeResult, func(ctx context.Context, _ string, _ protocol.Envelope) error {
					close(bEntered)
					<-bRelease
					err := p.DB.Tx(ctx, func(tx *sql.Tx) error {
						_, err := tx.ExecContext(ctx, `INSERT INTO biz (id) VALUES ('B')`)
						return err
					})
					wrote <- err
					return err
				})
			})
			defer resumeA()
			defer resumeB()
			defer resumeTx()
			defer resumeDisconnect()
			if _, err := p.DB.Exec(`CREATE TABLE biz (id TEXT PRIMARY KEY)`); err != nil {
				t.Fatal(err)
			}
			old := newNode(t, p, "a")
			a := connect(t, p, old)
			freshSecret := protocol.NewSecret()
			freshHash := hashOf(t, freshSecret)
			if op == "activate" {
				rotate := enqueue(t, p, old.nodeID, protocol.TypeCredentialRotate, protocol.CredentialRotate{})
				a.recv()
				a.send(protocol.TypeResult, rotate, protocol.CredentialRotateResult{SecretSHA256: freshHash})
				if e := a.recv(); e.Type != protocol.TypeAck {
					t.Fatal(e)
				}
			}
			a.send(protocol.TypeStatsBatch, "", protocol.StatsBatch{})
			awaitSignal(t, aEntered, "A 开始处理")
			cmdID := enqueue(t, p, old.nodeID, protocol.TypeInstanceControl, protocol.InstanceControl{})
			result := make(chan int, 1)
			var fresh *agent
			switch op {
			case "activate":
				fresh = open(t, p, credential{old.nodeID, freshSecret})
				fresh.send(protocol.TypeHello, "", hello())
			case "reenroll":
				code := p.Code("", old.nodeID)
				go func() { status, _ := enroll(t, p, code, freshHash); result <- status }()
			case "revoke":
				go func() { result <- p.Do("POST", "/nodes/"+old.nodeID+"/credential/revoke", nil, nil) }()
			case "delete":
				go func() { result <- p.Do("DELETE", "/nodes/"+old.nodeID, nil, nil) }()
			}
			awaitSignal(t, timedOut, "变更等 A 超时")
			resumeA()
			b := connect(t, p, old)
			e := b.recv()
			if op == "activate" && e.Type == protocol.TypeCredentialRotate {
				e = b.recv() // 待启用的凭证对应的更换命令也会重发
			}
			if e.ID != cmdID {
				t.Fatalf("B 未收到命令：%+v", e)
			}
			b.send(protocol.TypeResult, cmdID, protocol.InstanceReport{InstanceID: "i"})
			awaitSignal(t, bEntered, "B 到达业务事务前")
			resumeTx()
			awaitSignal(t, committed, "作废提交但尚未断开 B")
			resumeB()
			select {
			case err := <-wrote:
				if err == nil || p.Count(`SELECT COUNT(*) FROM biz`) != 0 {
					t.Fatalf("B 在凭证失效后写入了业务表：%v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("B 未完成业务写入尝试")
			}
			resumeDisconnect()
			if fresh != nil {
				if e := fresh.recv(); e.Type != protocol.TypeWelcome {
					t.Fatal(e)
				}
			} else {
				want := http.StatusNoContent
				if op == "reenroll" {
					want = http.StatusOK
				}
				select {
				case got := <-result:
					if got != want {
						t.Fatalf("变更响应 %d，预期 %d", got, want)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("变更未完成")
				}
			}
		})
	}
}

func TestResultReplayAfterBusinessCommit(t *testing.T) {
	t.Parallel()
	committed, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	first := sync.OnceFunc(func() { close(committed); <-release })
	var attempts atomic.Int32
	var p *nodetest.Panel
	p = newPanel(t, func(m *node.Module) {
		m.BeforeAccept(first)
		m.Handle(protocol.TypeResult, func(ctx context.Context, _ string, e protocol.Envelope) error {
			attempts.Add(1)
			return p.DB.Tx(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `INSERT INTO biz (id) VALUES (?) ON CONFLICT DO NOTHING`, e.ReplyTo); err != nil {
					return err
				}
				return nil
			})
		})
	})
	defer resume()
	if _, err := p.DB.Exec(`CREATE TABLE biz (id TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	cred := newNode(t, p, "replay")
	old := connect(t, p, cred)
	cmd := enqueue(t, p, cred.nodeID, protocol.TypeInstanceControl, protocol.InstanceControl{})
	old.recv()
	old.send(protocol.TypeResult, cmd, protocol.InstanceReport{InstanceID: "i"})
	awaitSignal(t, committed, "业务已提交")
	if n := p.Count(`SELECT COUNT(*) FROM biz WHERE id = ?`, cmd); n != 1 || status(p, cmd) != "sent" {
		t.Fatalf("应只提交了业务结果：写入 %d，命令状态 %s", n, status(p, cmd))
	}
	_ = old.ws.CloseNow()
	eventually(t, "旧连接已取消", func() bool { return !p.Node.Online(cred.nodeID) })
	resume()
	fresh := connect(t, p, cred)
	if e := fresh.recv(); e.ID != cmd {
		t.Fatalf("命令未重发：%+v", e)
	}
	fresh.send(protocol.TypeResult, cmd, protocol.InstanceReport{InstanceID: "i"})
	eventually(t, "重放使命令正常结束", func() bool { return status(p, cmd) == "succeeded" })
	if n := p.Count(`SELECT COUNT(*) FROM biz`); n != 1 || attempts.Load() != 2 {
		t.Fatalf("应处理两次，只生效一次：处理 %d，写入 %d", attempts.Load(), n)
	}
}
