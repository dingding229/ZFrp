package node_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/id"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/node/nodetest"
)

func newPanel(t *testing.T, setup func(*node.Module)) *nodetest.Panel {
	return nodetest.New(t, func(m *node.Module) {
		m.FastTimers()
		if setup != nil {
			setup(m)
		}
	})
}

func hashOf(t *testing.T, secret string) string {
	t.Helper()
	h, err := protocol.HashSecret(secret)
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h)
}

type enrollReply struct {
	NodeID   string `json:"node_id"`
	NodeName string `json:"node_name"`
	Error    struct{ Code string }
}

func enroll(t *testing.T, p *nodetest.Panel, code, hash string) (int, enrollReply) {
	t.Helper()
	raw, _ := json.Marshal(protocol.EnrollRequest{Code: code, SecretSHA256: hash, Hostname: "h", OS: "linux", Arch: "amd64", AgentVersion: "t"})
	resp, err := http.Post(p.URL+protocol.EnrollPath, "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Error(err)
		return 0, enrollReply{}
	}
	defer resp.Body.Close()
	var out enrollReply
	body, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(body, &out); err != nil {
		t.Errorf("%d %s", resp.StatusCode, body)
	}
	return resp.StatusCode, out
}

// credential 是一台已注册设备的凭证。
type credential struct{ nodeID, secret string }

func (c credential) String() string { return c.nodeID + "." + c.secret }

func newNode(t *testing.T, p *nodetest.Panel, name string) credential {
	t.Helper()
	secret := protocol.NewSecret()
	status, out := enroll(t, p, p.Code(name, ""), hashOf(t, secret))
	if status != 200 {
		t.Fatalf("注册失败: %d %+v", status, out)
	}
	return credential{out.NodeID, secret}
}

// agent 是手工控制的客户端，用来发送真实 agent 不会发送的内容。
type agent struct {
	t  *testing.T
	ws *websocket.Conn
}

func dial(t *testing.T, p *nodetest.Panel, authorization string) (*websocket.Conn, int) {
	t.Helper()
	ws, resp, err := websocket.Dial(t.Context(), p.URL+protocol.ConnectPath, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {authorization}}})
	if err != nil {
		if resp == nil {
			t.Fatal(err)
		}
		return nil, resp.StatusCode
	}
	t.Cleanup(func() { ws.CloseNow() })
	return ws, resp.StatusCode
}

func open(t *testing.T, p *nodetest.Panel, c credential) *agent {
	t.Helper()
	ws, status := dial(t, p, "Bearer "+c.String())
	if ws == nil {
		t.Fatalf("连接被拒绝: HTTP %d", status)
	}
	return &agent{t, ws}
}

func hello() protocol.Hello {
	return protocol.Hello{ProtocolMin: 1, ProtocolMax: 1, AgentVersion: "t", BootID: id.New("boot"),
		Capabilities: []string{protocol.CapFRPC, protocol.CapLogs}, Instances: []protocol.InstanceReport{}}
}

// connect 完成握手并等待面板登记。
func connect(t *testing.T, p *nodetest.Panel, c credential) *agent {
	t.Helper()
	a := open(t, p, c)
	a.send(protocol.TypeHello, "", hello())
	if e := a.recv(); e.Type != protocol.TypeWelcome {
		t.Fatalf("应收到 welcome，实际 %+v", e)
	}
	eventually(t, "节点在线", func() bool { return p.Node.Online(c.nodeID) })
	return a
}

func (a *agent) send(t protocol.Type, replyTo string, payload any) string {
	a.t.Helper()
	e, err := protocol.NewEnvelope(id.New("msg"), t, replyTo, payload)
	if err != nil {
		a.t.Fatal(err)
	}
	a.sendEnvelope(e)
	return e.ID
}

func (a *agent) sendEnvelope(e protocol.Envelope) {
	a.t.Helper()
	raw, err := json.Marshal(e)
	if err != nil {
		a.t.Fatal(err)
	}
	if err := a.ws.Write(a.t.Context(), websocket.MessageText, raw); err != nil {
		a.t.Fatal(err)
	}
}

func (a *agent) read(d time.Duration) (protocol.Envelope, error) {
	ctx, cancel := context.WithTimeout(a.t.Context(), d)
	defer cancel()
	_, raw, err := a.ws.Read(ctx)
	if err != nil {
		return protocol.Envelope{}, err
	}
	return protocol.ParseEnvelope(raw)
}

func (a *agent) recv() protocol.Envelope {
	a.t.Helper()
	e, err := a.read(5 * time.Second)
	if err != nil {
		a.t.Fatalf("读取消息: %v", err)
	}
	return e
}

// silent 确认一小段时间内没有消息。之后连接不可再用。
func (a *agent) silent() {
	a.t.Helper()
	if e, err := a.read(300 * time.Millisecond); err == nil {
		a.t.Fatalf("不应收到消息: %+v", e)
	}
}

func (a *agent) closed(code websocket.StatusCode) string {
	a.t.Helper()
	for {
		_, err := a.read(5 * time.Second)
		if err == nil {
			continue
		}
		if got := websocket.CloseStatus(err); got != code {
			a.t.Fatalf("关闭码应为 %d，实际 %d（%v）", code, got, err)
		}
		return err.Error()
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("超时：%s", what)
}

func countEvents(p *nodetest.Panel, nodeID, typ string) int {
	return p.Count(`SELECT COUNT(*) FROM node_events WHERE node_id = ? AND type = ?`, nodeID, typ)
}
