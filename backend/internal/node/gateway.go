package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/id"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const (
	statsInterval = 60 * time.Second
	inboundQueue  = 256
	maxIDLen      = 64
)

var errOffline = apierr.Conflict("node_offline", "节点不在线")

// conn 是一个已完成握手的 agent 连接。
type conn struct {
	m         *Module
	principal httpapi.Principal
	ws        *websocket.Conn
	hello     protocol.Hello

	ctx    context.Context // 连接结束后取消
	cancel context.CancelFunc
	queue  chan protocol.Envelope
	wake   chan struct{}
	ready  chan struct{} // 对账完成后关闭，此后才发送排队的命令

	lastMessage atomic.Int64 // UTC 毫秒
	retired     atomic.Bool  // 已被取代或正在关闭，不再处理其消息
	closeOnce   sync.Once

	mu    sync.Mutex
	calls map[string]chan protocol.Envelope
	sent  map[string]bool // 本次连接已发送的持久命令
}

func (m *Module) current(nodeID string) *conn {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.conns[nodeID]
}

func (m *Module) Online(nodeID string) bool { return m.current(nodeID) != nil }

func (m *Module) onlineIDs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := make([]string, 0, len(m.conns))
	for nodeID := range m.conns {
		ids = append(ids, nodeID)
	}
	return ids
}

func (m *Module) Handle(t protocol.Type, h MessageHandler) { m.handlers[t] = append(m.handlers[t], h) }
func (m *Module) OnConnect(h ConnectHandler)               { m.onConnect = append(m.onConnect, h) }

func (m *Module) lockNode(nodeID string) (unlock func()) {
	v, _ := m.locks.LoadOrStore(nodeID, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (m *Module) handleConnect(w http.ResponseWriter, r *http.Request) error {
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return apierr.New(http.StatusServiceUnavailable, "not_ready", "面板正在停止")
	}
	m.wg.Add(1)
	m.mu.Unlock()
	defer m.wg.Done()

	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return nil // Accept 已写入错误响应
	}
	defer ws.CloseNow()
	ws.SetReadLimit(protocol.MaxMessageBytes)
	// 不随请求取消：停止面板时由 shutdown 以正常关闭码断开。
	m.serve(context.WithoutCancel(r.Context()), ws, httpapi.PrincipalFrom(r.Context()))
	return nil
}

func (m *Module) serve(ctx context.Context, ws *websocket.Conn, p httpapi.Principal) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	log := m.Log.With("node_id", p.NodeID)
	c := &conn{m: m, principal: p, ws: ws, ctx: ctx, cancel: cancel, queue: make(chan protocol.Envelope, inboundQueue),
		wake: make(chan struct{}, 1), ready: make(chan struct{}), calls: map[string]chan protocol.Envelope{}, sent: map[string]bool{}}

	if err := c.handshake(); err != nil {
		log.Warn("agent 握手失败", "error", err)
		return
	}
	c.lastMessage.Store(time.Now().UnixMilli())
	if m.beforeRegister != nil {
		m.beforeRegister()
	}
	if !m.register(c) {
		c.close(websocket.StatusGoingAway, "panel shutting down")
		return
	}
	defer m.unregister(c)
	// 吊销先提交再断开现有连接。若它发生在握手与登记之间，上面的断开会漏掉本连接，因此登记后再查一次。
	if valid, err := m.credentialValid(ctx, p); err != nil || !valid {
		if err != nil {
			log.Error("核对凭证失败", "error", err)
			c.close(websocket.StatusInternalError, "internal error")
		} else {
			c.close(protocol.CloseCredentialRevoked, "credential revoked")
		}
		return
	}
	log.Info("节点已连接", "agent_version", c.hello.AgentVersion, "boot_id", c.hello.BootID)
	m.recordEvent(ctx, p.NodeID, protocol.LevelInfo, "node.online", "节点已连接")
	m.publishNode(p.NodeID)

	var wg sync.WaitGroup
	wg.Go(c.process)
	wg.Go(c.sendCommands)
	wg.Go(c.watch)
	err := c.read()
	cancel()
	wg.Wait()
	log.Info("节点连接已结束", "reason", err.Error())
}

func (c *conn) handshake() error {
	m := c.m
	ctx, cancel := context.WithTimeout(c.ctx, m.timing.hello)
	defer cancel()
	defer context.AfterFunc(m.stopping, cancel)()
	e, err := c.next(ctx)
	if err != nil {
		return err
	}
	if e.Type != protocol.TypeHello {
		c.close(protocol.CloseProtocolError, "first message must be hello")
		return fmt.Errorf("第一条消息是 %s 而不是 hello", clip(string(e.Type), 64))
	}
	if c.hello, err = protocol.Decode[protocol.Hello](e); err != nil {
		c.close(protocol.CloseProtocolError, "invalid hello")
		return err
	}
	version, err := protocol.Negotiate(c.hello.ProtocolMin, c.hello.ProtocolMax)
	if err != nil {
		m.recordEvent(c.ctx, c.principal.NodeID, protocol.LevelError, "node.protocol_unsupported",
			fmt.Sprintf("agent %s 支持协议版本 %d-%d，面板支持 %d-%d，请升级较旧的一方", clip(c.hello.AgentVersion, 64),
				c.hello.ProtocolMin, c.hello.ProtocolMax, protocol.MinVersion, protocol.MaxVersion))
		c.close(protocol.CloseVersionUnsupported, fmt.Sprintf("panel supports protocol %d-%d, agent %d-%d",
			protocol.MinVersion, protocol.MaxVersion, c.hello.ProtocolMin, c.hello.ProtocolMax))
		return err
	}
	c.hello.Capabilities = append([]string{}, c.hello.Capabilities...)
	caps, err := json.Marshal(c.hello.Capabilities)
	if err != nil {
		return err
	}
	switch err := m.admit(ctx, c.principal, c.hello, version, string(caps), httpapi.ClientIP(ctx)); {
	case errors.Is(err, errCredentialRevoked):
		c.close(protocol.CloseCredentialRevoked, "credential revoked")
		return err
	case err != nil:
		c.close(websocket.StatusInternalError, "internal error")
		return err
	}
	welcome, err := protocol.NewEnvelope(id.New("msg"), protocol.TypeWelcome, "", protocol.Welcome{Protocol: version, NodeID: c.principal.NodeID,
		ServerTime: time.Now().UTC(), HeartbeatSeconds: max(1, int(m.timing.heartbeat.Seconds())), StatsIntervalSeconds: int(statsInterval.Seconds())})
	if err != nil {
		return err
	}
	return c.write(welcome)
}

// register 让 c 成为节点的有效连接，并断开旧连接。
func (m *Module) register(c *conn) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closing {
		return false
	}
	old := m.conns[c.principal.NodeID]
	m.conns[c.principal.NodeID] = c
	if old != nil {
		old.retired.Store(true)
		m.wg.Go(func() { m.replace(old, c) })
	}
	return true
}

// replace 关闭被取代的连接。旧连接若仍有响应，说明有两个程序在用同一凭证；
// 若没有响应，只是 agent 断网后重连，不需要警告。
func (m *Module) replace(old, by *conn) {
	ctx, cancel := context.WithTimeout(old.ctx, m.timing.probe)
	alive := old.ws.Ping(ctx) == nil
	cancel()
	if alive {
		m.Log.Warn("同一节点凭证同时建立了两个连接", "node_id", old.principal.NodeID)
		m.recordEvent(context.WithoutCancel(by.ctx), old.principal.NodeID, protocol.LevelWarning, "node.duplicate_connection",
			"同一节点凭证同时建立了两个连接，旧连接已断开。如果反复出现，说明凭证被复制到了多台设备，请吊销后分别接入")
	}
	old.close(protocol.CloseReplaced, "replaced by a new connection")
}

func (m *Module) unregister(c *conn) {
	nodeID := c.principal.NodeID
	m.mu.Lock()
	wasCurrent := m.conns[nodeID] == c
	if wasCurrent {
		delete(m.conns, nodeID)
	}
	closing := m.closing
	m.mu.Unlock()
	if !wasCurrent || closing {
		return
	}
	ctx := context.WithoutCancel(c.ctx)
	if _, err := m.DB.ExecContext(ctx, `UPDATE nodes SET last_seen_at = ? WHERE id = ?`, c.lastMessage.Load(), nodeID); err != nil {
		m.Log.Error("更新最后在线时间失败", "node_id", nodeID, "error", err)
	}
	m.recordOffline(ctx, nodeID)
	m.publishNode(nodeID)
}

// recordOffline 记录离线事件；节点刚被删除时没有可关联的行，直接跳过。
func (m *Module) recordOffline(ctx context.Context, nodeID string) {
	if _, err := m.node(ctx, m.DB, nodeID); err != nil {
		return
	}
	m.recordEvent(ctx, nodeID, protocol.LevelWarning, "node.offline", "节点已断开")
}

// disconnect 断开节点当前的连接，除非它使用 keepCredential。返回时该连接已不再处理任何消息。
func (m *Module) disconnect(nodeID, keepCredential string, code websocket.StatusCode, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.conns[nodeID]
	if c == nil || keepCredential != "" && c.principal.CredentialID == keepCredential {
		return
	}
	delete(m.conns, nodeID)
	c.retired.Store(true)
	m.wg.Go(func() { c.close(code, reason) })
}

func (m *Module) shutdown() {
	m.mu.Lock()
	m.closing = true
	for _, c := range m.conns {
		m.wg.Go(func() { c.close(websocket.StatusGoingAway, "panel shutting down") })
	}
	m.mu.Unlock()
	m.stop()
	m.wg.Wait()
}

// close 发送关闭码并结束连接；对方没有及时确认时强制断开。
func (c *conn) close(code websocket.StatusCode, reason string) {
	c.retired.Store(true)
	c.closeOnce.Do(func() {
		t := time.AfterFunc(c.m.timing.closeGrace, c.cancel)
		defer t.Stop()
		c.ws.Close(code, reason)
		c.cancel()
	})
}

func (c *conn) next(ctx context.Context) (protocol.Envelope, error) {
	typ, raw, err := c.ws.Read(ctx)
	if err != nil {
		return protocol.Envelope{}, err
	}
	e, err := protocol.ParseEnvelope(raw)
	if err == nil && (typ != websocket.MessageText || len(e.ID) > maxIDLen || len(e.ReplyTo) > maxIDLen) {
		err = errors.New("消息格式不符合协议")
	}
	if err != nil {
		c.close(protocol.CloseProtocolError, "invalid message")
	}
	return e, err
}

// read 只负责收取和分发，不做耗时操作：处理函数可能正在通过 Call 等待这里收到的结果。
func (c *conn) read() error {
	for {
		e, err := c.next(c.ctx)
		if err != nil {
			return err
		}
		c.lastMessage.Store(time.Now().UnixMilli())
		if c.retired.Load() {
			continue // 仍需读取，才能收到对方的 pong 与关闭确认
		}
		if e.Type == protocol.TypeResult && c.deliver(e) {
			continue
		}
		select {
		case c.queue <- e:
		case <-c.ctx.Done():
			return c.ctx.Err()
		}
	}
}

// process 先对账，再依次处理收到的消息。
func (c *conn) process() {
	unlock := c.m.lockNode(c.principal.NodeID)
	err := c.reconcile()
	unlock()
	if err != nil {
		c.m.Log.Error("对账失败，断开后重试", "node_id", c.principal.NodeID, "error", err)
		c.close(websocket.StatusInternalError, "reconcile failed")
		return
	}
	close(c.ready)
	for {
		select {
		case <-c.ctx.Done():
			return
		case e := <-c.queue:
			c.handle(e)
		}
	}
}

func (c *conn) reconcile() error {
	for _, h := range c.m.onConnect {
		if c.retired.Load() {
			return nil
		}
		if err := guard(func() error { return h(c.ctx, c.principal.NodeID, c.hello) }); err != nil {
			return err
		}
	}
	return nil
}

func (c *conn) handle(e protocol.Envelope) {
	unlock := c.m.lockNode(c.principal.NodeID)
	defer unlock()
	if c.retired.Load() { // 等待期间可能已被吊销或取代；需要确认的消息会由新连接重发
		return
	}
	m, nodeID := c.m, c.principal.NodeID
	log := m.Log.With("node_id", nodeID, "type", clip(string(e.Type), 64), "id", e.ID)
	var ack bool
	var err error
	switch e.Type {
	case protocol.TypeEvent:
		ack, err = c.handleEvent(e)
	case protocol.TypeResult:
		ack, err = c.handleResult(e)
		if err != nil && c.ctx.Err() == nil {
			c.retryCommand(e.ReplyTo)
		}
	case protocol.TypeProgress:
		var t protocol.Type
		if t, err = m.openCommand(c.ctx, nodeID, e.ReplyTo); err == nil && t != "" {
			_, err = m.invoke(c.ctx, nodeID, e)
		}
	case protocol.TypeHello, protocol.TypeWelcome, protocol.TypeAck:
		log.Warn("忽略不应出现的消息")
	default:
		var handled bool
		handled, err = m.invoke(c.ctx, nodeID, e)
		// 没有处理函数时不确认样本，由 agent 继续保留。
		ack = handled && e.Type == protocol.TypeStatsBatch
	}
	if err != nil {
		if c.ctx.Err() == nil {
			log.Error("处理 agent 消息失败", "error", err)
		}
		return
	}
	if ack {
		c.ack(e.ID)
	}
}

func (c *conn) ack(msgID string) {
	e, err := protocol.NewEnvelope(id.New("msg"), protocol.TypeAck, msgID, nil)
	if err == nil {
		err = c.write(e)
	}
	if err != nil && c.ctx.Err() == nil {
		c.m.Log.Debug("发送确认失败", "node_id", c.principal.NodeID, "error", err)
	}
}

func (c *conn) handleEvent(e protocol.Envelope) (ack bool, err error) {
	v, err := protocol.Decode[protocol.Event](e)
	if err != nil || !validLevel(v.Level) || v.Type == "" {
		c.m.Log.Warn("丢弃格式无效的事件", "node_id", c.principal.NodeID, "id", e.ID)
		return true, nil // 重发也不会变好
	}
	if err := c.m.saveEvent(c.ctx, c.principal.NodeID, e.ID, v); err != nil {
		return false, err
	}
	_, err = c.m.invoke(c.ctx, c.principal.NodeID, e)
	return err == nil, err
}

// handleResult 只接受本节点尚未结束的命令，重复或伪造的结果直接忽略。
func (c *conn) handleResult(e protocol.Envelope) (ack bool, err error) {
	m, nodeID := c.m, c.principal.NodeID
	t, err := m.openCommand(c.ctx, nodeID, e.ReplyTo)
	if err != nil || t == "" {
		return false, err
	}
	if t == protocol.TypeCredentialRotate {
		return c.handleRotateResult(e)
	}
	if _, err := m.invoke(c.ctx, nodeID, e); err != nil {
		return false, err
	}
	status := "succeeded"
	if e.Error != nil {
		status = "failed"
	}
	if err := finishCommand(c.ctx, m.DB, e.ReplyTo, status, e.Error); err != nil {
		return false, err
	}
	c.mu.Lock()
	delete(c.sent, e.ReplyTo)
	c.mu.Unlock()
	if t == protocol.TypeInstanceUpgrade {
		c.wakeSender()
	}
	return false, nil
}

// handleRotateResult 保存新哈希并确认。命令保持未完成，直到 agent 用新凭证连接成功。
func (c *conn) handleRotateResult(e protocol.Envelope) (ack bool, err error) {
	m, nodeID := c.m, c.principal.NodeID
	failure := e.Error
	if failure == nil {
		r, err := protocol.Decode[protocol.CredentialRotateResult](e)
		if err == nil {
			err = m.storePending(c.ctx, nodeID, r)
		} else {
			err = errInvalidHash
		}
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, errInvalidHash) && !errors.Is(err, errCredentialRevoked) {
			return false, err
		}
		failure = &protocol.Error{Code: protocol.ErrInvalid, Message: err.Error()}
	}
	return false, m.failRotate(c.ctx, nodeID, e.ReplyTo, "failed", *failure)
}

// invoke 依次调用处理函数，返回是否有处理函数。
func (m *Module) invoke(ctx context.Context, nodeID string, e protocol.Envelope) (bool, error) {
	hs := m.handlers[e.Type]
	for _, h := range hs {
		if err := guard(func() error { return h(ctx, nodeID, e) }); err != nil {
			return true, err
		}
	}
	return len(hs) > 0, nil
}

// guard 把 panic 转换为错误：处理函数在后台协程中运行，不能因一条消息让面板退出。
func guard(fn func() error) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("panic: %v\n%s", v, debug.Stack())
		}
	}()
	return fn()
}

func (c *conn) wakeSender() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// retryCommand 稍后重发命令，让 agent 再次返回已保存的结果。
func (c *conn) retryCommand(cmdID string) {
	time.AfterFunc(c.m.timing.retry, func() {
		c.mu.Lock()
		delete(c.sent, cmdID)
		c.mu.Unlock()
		c.wakeSender()
	})
}

func (c *conn) wasSent(cmdID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sent[cmdID]
}

func (c *conn) sendCommands() {
	select {
	case <-c.ready:
	case <-c.ctx.Done():
		return
	}
	for {
		if err := c.flush(); err != nil && c.ctx.Err() == nil {
			c.m.Log.Warn("发送命令失败，稍后重试", "node_id", c.principal.NodeID, "error", err)
			time.AfterFunc(time.Second, c.wakeSender)
		}
		select {
		case <-c.ctx.Done():
			return
		case <-c.wake:
		}
	}
}

func (c *conn) flush() error {
	m, nodeID := c.m, c.principal.NodeID
	if c.retired.Load() {
		return nil
	}
	select {
	case m.flushes <- struct{}{}:
	case <-c.ctx.Done():
		return nil
	}
	b, err := m.takeCommands(c.ctx, nodeID, c.wasSent)
	<-m.flushes
	if err != nil {
		return err
	}
	for _, cmdID := range b.expired {
		if err := m.closeCommand(c.ctx, nodeID, cmdID, "expired", expiredError); err != nil {
			return err
		}
	}
	for _, cmdID := range b.superseded {
		if err := m.closeCommand(c.ctx, nodeID, cmdID, "expired", protocol.Error{Code: protocol.ErrSuperseded, Message: "已被更新的修订取代"}); err != nil {
			return err
		}
	}
	for _, cmd := range b.send {
		if missing := c.missing(cmd.typ, cmd.payload); missing != "" {
			if err := m.closeCommand(c.ctx, nodeID, cmd.id, "failed", protocol.Error{Code: protocol.ErrUnsupported, Message: "节点不支持该操作，请升级 agent（缺少 " + missing + "）"}); err != nil {
				return err
			}
			continue
		}
		c.mu.Lock()
		c.sent[cmd.id] = true
		c.mu.Unlock()
		if err := c.write(protocol.Envelope{ID: cmd.id, Type: cmd.typ, SentAt: time.Now().UTC(), Payload: cmd.payload}); err != nil {
			c.cancel() // 写到一半的连接不能再用；重连后重发
			return err
		}
	}
	return nil
}

// missing 返回执行该命令所需、而 agent 没有声明的能力。
func (c *conn) missing(t protocol.Type, payload []byte) string {
	need := ""
	switch t {
	case protocol.TypeInstanceApply:
		var v struct {
			Kind protocol.Kind `json:"kind"`
		}
		if json.Unmarshal(payload, &v) == nil {
			need = string(v.Kind) // 能力名与类型名相同
		}
	case protocol.TypeInstanceUpgrade:
		need = protocol.CapUpgrade
	case protocol.TypeLogsQuery, protocol.TypeLogsSubscribe, protocol.TypeLogsUnsubscribe:
		need = protocol.CapLogs
	}
	if need == "" || slices.Contains(c.hello.Capabilities, need) {
		return ""
	}
	return need
}

func (m *Module) Call(ctx context.Context, nodeID string, t protocol.Type, payload any) (protocol.Envelope, error) {
	var none protocol.Envelope
	if !t.IsCommand() || t.Durable() {
		return none, fmt.Errorf("命令 %s 应使用 Enqueue", t)
	}
	c := m.current(nodeID)
	if c == nil {
		return none, errOffline
	}
	e, err := protocol.NewEnvelope(id.New(id.Command), t, "", payload)
	if err != nil {
		return none, err
	}
	if missing := c.missing(t, e.Payload); missing != "" {
		return none, &protocol.Error{Code: protocol.ErrUnsupported, Message: "节点不支持该操作，请升级 agent（缺少 " + missing + "）"}
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, m.timing.call)
		defer cancel()
	}
	reply := make(chan protocol.Envelope, 1)
	c.mu.Lock()
	c.calls[e.ID] = reply
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.calls, e.ID)
		c.mu.Unlock()
	}()
	if err := c.write(e); err != nil {
		return none, errOffline.WithCause(err)
	}
	select {
	case r := <-reply:
		if r.Error != nil {
			return r, r.Error
		}
		return r, nil
	case <-c.ctx.Done():
		return none, errOffline
	case <-ctx.Done():
		return none, apierr.New(http.StatusGatewayTimeout, "node_timeout", "节点没有及时响应").WithCause(ctx.Err())
	}
}

func (c *conn) deliver(e protocol.Envelope) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	reply, ok := c.calls[e.ReplyTo]
	if ok {
		delete(c.calls, e.ReplyTo)
		reply <- e
	}
	return ok
}

// watch 定期探测连接，三个周期没有收到任何消息即断开。
func (c *conn) watch() {
	hb := c.m.timing.heartbeat
	t := time.NewTicker(hb)
	defer t.Stop()
	saved := time.Now()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
		}
		last := time.UnixMilli(c.lastMessage.Load())
		if time.Since(last) >= 3*hb {
			c.m.Log.Warn("节点长时间没有消息，断开连接", "node_id", c.principal.NodeID)
			c.close(websocket.StatusPolicyViolation, "heartbeat timeout")
			return
		}
		ctx, cancel := context.WithTimeout(c.ctx, hb)
		_ = c.ws.Ping(ctx) // 仅用于保活与探测；是否离线只看收到的消息
		cancel()
		if time.Since(saved) >= time.Minute {
			saved = time.Now()
			if _, err := c.m.DB.ExecContext(c.ctx, `UPDATE nodes SET last_seen_at = ? WHERE id = ?`, store.Millis(last), c.principal.NodeID); err != nil && c.ctx.Err() == nil {
				c.m.Log.Error("更新最后在线时间失败", "node_id", c.principal.NodeID, "error", err)
			}
		}
	}
}

func (c *conn) write(e protocol.Envelope) error {
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.ctx, c.m.timing.write)
	defer cancel()
	return c.ws.Write(ctx, websocket.MessageText, raw)
}
