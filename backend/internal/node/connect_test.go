package node_test

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/node/nodetest"
)

func TestForgedCredentials(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	a, b := newNode(t, p, "a"), newNode(t, p, "b")
	rawHash, _ := hex.DecodeString(hashOf(t, a.secret))
	for why, header := range map[string]string{
		"没有凭证":        "",
		"错误的方式":       "Basic " + a.String(),
		"缺少密钥":        "Bearer " + a.nodeID,
		"空密钥":         "Bearer " + a.nodeID + ".",
		"随机密钥":        "Bearer " + a.nodeID + "." + protocol.NewSecret(),
		"用别的节点的密钥":    "Bearer " + a.nodeID + "." + b.secret,
		"用数据库中的哈希当密钥": "Bearer " + a.nodeID + "." + base64.RawURLEncoding.EncodeToString(rawHash),
		"截断的密钥":       "Bearer " + a.nodeID + "." + a.secret[:42],
		"密钥后附加内容":     "Bearer " + a.String() + "AA",
		"带填充":         "Bearer " + a.String() + "=",
		"没有节点 ID":     "Bearer ." + a.secret,
		"不存在的节点":      "Bearer nod_x." + a.secret,
		"SQL 通配":      "Bearer %." + a.secret,
	} {
		if _, status := dial(t, p, header); status != 401 {
			t.Errorf("%s: HTTP %d", why, status)
		}
	}
	connect(t, p, a) // 正确的凭证不受影响
}

func TestRevoke(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	c, other := newNode(t, p, "a"), newNode(t, p, "b")
	conn, unaffected := connect(t, p, c), connect(t, p, other)
	if status := p.Do("POST", "/nodes/"+c.nodeID+"/credential/revoke", nil, nil); status != 204 {
		t.Fatal(status)
	}
	if p.Node.Online(c.nodeID) {
		t.Fatal("接口返回后节点仍显示在线")
	}
	conn.closed(protocol.CloseCredentialRevoked)
	if _, status := dial(t, p, "Bearer "+c.String()); status != 401 {
		t.Fatalf("吊销后重连: %d", status)
	}
	var v struct {
		CredentialStatus string `json:"credential_status"`
		Online           bool
	}
	if p.Do("GET", "/nodes/"+c.nodeID, nil, &v); v.CredentialStatus != "revoked" || v.Online {
		t.Fatalf("%+v", v)
	}
	if !p.Node.Online(other.nodeID) {
		t.Fatal("影响了其他节点")
	}
	unaffected.send(protocol.TypeHeartbeat, "", protocol.Heartbeat{})
}

// 吊销发生在 HTTP 鉴权之后、hello 之前，也不能放行。
func TestRevokeDuringHandshake(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	c := newNode(t, p, "a")
	conn := open(t, p, c)
	p.Do("POST", "/nodes/"+c.nodeID+"/credential/revoke", nil, nil)
	conn.send(protocol.TypeHello, "", hello())
	// 必须在 hello 的事务中拒绝，不能先回复 welcome 再由登记时的核对断开。
	if e, err := conn.read(5 * time.Second); websocket.CloseStatus(err) != protocol.CloseCredentialRevoked {
		t.Fatalf("应直接以 4401 关闭: %+v %v", e, err)
	}
	if p.Node.Online(c.nodeID) {
		t.Fatal("不应在线")
	}
}

// 吊销恰好发生在握手通过之后、连接登记之前：此时没有连接可断开，必须由登记后的复查拦住。
func TestRevokeBeforeRegister(t *testing.T) {
	t.Parallel()
	var p *nodetest.Panel
	var c credential
	p = newPanel(t, func(m *node.Module) {
		m.BeforeRegister(func() { p.Do("POST", "/nodes/"+c.nodeID+"/credential/revoke", nil, nil) })
	})
	c = newNode(t, p, "a")
	conn := open(t, p, c)
	conn.send(protocol.TypeHello, "", hello())
	conn.closed(protocol.CloseCredentialRevoked)
	eventually(t, "节点离线", func() bool { return !p.Node.Online(c.nodeID) })
	if n := countEvents(p, c.nodeID, "node.online"); n != 0 {
		t.Fatal("不应视为上线")
	}
}

// 吊销恰好发生在登记前的核对之后：须等登记完成，再断开本连接。
func TestRevokeDuringRegister(t *testing.T) {
	t.Parallel()
	var p *nodetest.Panel
	var c credential
	p = newPanel(t, func(m *node.Module) {
		m.BeforeReplace(func() {
			go p.Do("POST", "/nodes/"+c.nodeID+"/credential/revoke", nil, nil)
			time.Sleep(50 * time.Millisecond)
		})
	})
	c = newNode(t, p, "a")
	conn := open(t, p, c)
	conn.send(protocol.TypeHello, "", hello())
	conn.closed(protocol.CloseCredentialRevoked)
	eventually(t, "节点离线", func() bool { return !p.Node.Online(c.nodeID) })
}

// 旧凭证的握手停在登记之前，期间节点以新凭证重新接入：放行后旧握手不得顶掉新连接。
func TestStaleHandshakeKeepsNewConnection(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(release) })
	p := newPanel(t, func(m *node.Module) {
		m.BeforeRegister(once(func() { close(entered); <-release }))
	})
	defer letGo() // 测试提前失败时，也要让面板能够停止
	old := newNode(t, p, "a")
	stale := open(t, p, old)
	stale.send(protocol.TypeHello, "", hello())
	<-entered
	secret := protocol.NewSecret()
	if s, _ := enroll(t, p, p.Code("", old.nodeID), hashOf(t, secret)); s != 200 {
		t.Fatal(s)
	}
	fresh := connect(t, p, credential{old.nodeID, secret})
	letGo()
	stale.closed(protocol.CloseCredentialRevoked)
	msgID := fresh.send(protocol.TypeEvent, "", protocol.Event{Level: protocol.LevelInfo, Type: "x", Message: "m"})
	if e := fresh.recv(); e.Type != protocol.TypeAck || e.ReplyTo != msgID {
		t.Fatalf("新连接不可用: %+v", e)
	}
	if !p.Node.Online(old.nodeID) || countEvents(p, old.nodeID, "node.duplicate_connection") != 0 {
		t.Fatal("新连接受到影响")
	}
}

// 反复让吊销与连接同时发生，无论先后，最终都不能有连接存活。
func TestRevokeRace(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	for i := range 20 {
		c := newNode(t, p, "race"+string(rune('a'+i)))
		conn := open(t, p, c)
		conn.send(protocol.TypeHello, "", hello())
		if status := p.Do("POST", "/nodes/"+c.nodeID+"/credential/revoke", nil, nil); status != 204 {
			t.Fatal(status)
		}
		conn.closed(protocol.CloseCredentialRevoked)
		eventually(t, "节点离线", func() bool { return !p.Node.Online(c.nodeID) })
	}
}

func TestDuplicateConnection(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	c := newNode(t, p, "a")
	first := connect(t, p, c)
	closed := make(chan string, 1)
	go func() { closed <- first.closed(protocol.CloseReplaced) }() // 持续读取，因此会响应 ping
	time.Sleep(20 * time.Millisecond)
	second := connect(t, p, c)
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("旧连接没有断开")
	}
	eventually(t, "记录警告", func() bool { return countEvents(p, c.nodeID, "node.duplicate_connection") == 1 })
	if !p.Node.Online(c.nodeID) {
		t.Fatal("新连接应保持在线")
	}
	msgID := second.send(protocol.TypeEvent, "", protocol.Event{Level: protocol.LevelInfo, Type: "x", Message: "m"})
	if e := second.recv(); e.Type != protocol.TypeAck || e.ReplyTo != msgID {
		t.Fatalf("新连接不可用: %+v", e)
	}
	if n := countEvents(p, c.nodeID, "node.offline"); n != 0 {
		t.Fatal("旧连接断开被误报为节点离线")
	}
}

// 旧连接已经没有响应时，是断网后的正常重连，不应警告。
func TestReconnectIsNotDuplicate(t *testing.T) {
	p := newPanel(t, nil)
	c := newNode(t, p, "a")
	connect(t, p, c) // 不再读取，相当于网络中断
	connect(t, p, c)
	time.Sleep(time.Second)
	if n := countEvents(p, c.nodeID, "node.duplicate_connection"); n != 0 {
		t.Fatal("误报")
	}
	if !p.Node.Online(c.nodeID) {
		t.Fatal("应在线")
	}
}

func TestProtocolVersion(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	c := newNode(t, p, "a")
	connect(t, p, c)
	conn := open(t, p, c)
	h := hello()
	h.ProtocolMin, h.ProtocolMax = protocol.MaxVersion+1, protocol.MaxVersion+3
	conn.send(protocol.TypeHello, "", h)
	if reason := conn.closed(protocol.CloseVersionUnsupported); !strings.Contains(reason, "panel supports protocol 1-1, agent 2-4") {
		t.Fatalf("原因不明确: %s", reason)
	}
	var list struct {
		Items []struct{ Type, Level, Message string }
	}
	p.Do("GET", "/events?level=error&node_id="+c.nodeID, nil, &list)
	if len(list.Items) != 1 || list.Items[0].Type != "node.protocol_unsupported" || !strings.Contains(list.Items[0].Message, "2-4") {
		t.Fatalf("%+v", list)
	}
	if !p.Node.Online(c.nodeID) {
		t.Fatal("握手失败的连接不应取代已有连接")
	}
}

func TestBadHandshake(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	c := newNode(t, p, "a")
	for why, raw := range map[string]string{
		"不是 JSON":   "hello",
		"缺少 id":     `{"type":"hello"}`,
		"没有先 hello": `{"id":"1","type":"heartbeat","payload":{}}`,
		"hello 为空":  `{"id":"1","type":"hello"}`,
		"id 过长":     `{"id":"` + strings.Repeat("x", 65) + `","type":"hello","payload":{"protocol_min":1,"protocol_max":1}}`,
	} {
		conn := open(t, p, c)
		if err := conn.ws.Write(t.Context(), websocket.MessageText, []byte(raw)); err != nil {
			t.Fatal(err)
		}
		conn.closed(protocol.CloseProtocolError)
		if p.Node.Online(c.nodeID) {
			t.Errorf("%s: 不应在线", why)
		}
	}
	// 一直不发 hello 会被断开。
	if _, err := open(t, p, c).read(3 * time.Second); err == nil || t.Context().Err() != nil {
		t.Fatal("应断开")
	}
	// 握手后发送无效消息同样断开。
	conn := connect(t, p, c)
	if err := conn.ws.Write(t.Context(), websocket.MessageBinary, []byte(`{"id":"1","type":"heartbeat"}`)); err != nil {
		t.Fatal(err)
	}
	conn.closed(protocol.CloseProtocolError)
}

func TestHeartbeatTimeout(t *testing.T) {
	p := newPanel(t, func(m *node.Module) { m.SetHeartbeat(100 * time.Millisecond) })
	c := newNode(t, p, "a")
	conn := connect(t, p, c)
	for range 8 {
		time.Sleep(50 * time.Millisecond)
		conn.send(protocol.TypeHeartbeat, "", protocol.Heartbeat{})
	}
	if !p.Node.Online(c.nodeID) {
		t.Fatal("有心跳时应在线")
	}
	eventually(t, "无消息后离线", func() bool { return !p.Node.Online(c.nodeID) })
	eventually(t, "记录离线事件", func() bool { return countEvents(p, c.nodeID, "node.offline") == 1 })
}

func TestStopClosesConnections(t *testing.T) {
	p := newPanel(t, nil)
	conn := connect(t, p, newNode(t, p, "a"))
	open(t, p, newNode(t, p, "b")) // 停在握手阶段
	done := make(chan struct{})
	go func() { conn.closed(websocket.StatusGoingAway); close(done) }()
	start := time.Now()
	p.Stop()
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("停止耗时 %v", d)
	}
	<-done
}

func TestCredentialEncoding(t *testing.T) {
	t.Parallel()
	s := protocol.NewSecret()
	if _, err := protocol.HashSecret(s); err != nil {
		t.Fatal(err)
	}
	// 32 字节编码后末位只有 4 个有效比特，改动多余比特不得被当作同一密钥。
	alphabet := "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	i := strings.IndexByte(alphabet, s[42])
	if _, err := protocol.HashSecret(s[:42] + string(alphabet[i|1])); err == nil {
		t.Fatal("非规范编码应被拒绝")
	}
	if _, err := protocol.HashSecret(s[:20] + "\n" + s[20:]); err == nil {
		t.Fatal("换行应被拒绝")
	}
	if raw, _ := json.Marshal(protocol.CredentialRotateResult{}); string(raw) != `{"secret_sha256":""}` {
		t.Fatal(string(raw))
	}
}
