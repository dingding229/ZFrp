package node

import (
	"context"
	"database/sql"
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
	statsInterval  = 60 * time.Second
	inboundQueue   = 1024
	inboundBytes   = 16 << 20 // 每个连接等待处理的消息总量，须大于 agent 的在途上限
	maxIDLen       = 64
	handlerTimeout = 30 * time.Second
)

var errOffline = apierr.Conflict("node_offline", "节点不在线")

// conn 是一个已完成握手的 agent 连接。
type conn struct {
	m         *Module
	principal httpapi.Principal
	ws        *websocket.Conn
	hello     protocol.Hello

	ctx      context.Context // 工作上下文，凭证失效时立即取消
	cancel   context.CancelFunc
	wireCtx  context.Context // 允许在取消业务处理后发送关闭码
	stopWire context.CancelFunc
	queue    chan protocol.Envelope
	queued   atomic.Int64 // queue 中消息的字节数
	wake     chan struct{}
	ready    chan struct{} // 对账完成后关闭，此后才发送排队的命令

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

func (m *Module) Online(nodeID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.conns[nodeID].active()
}

// ReadyForDeploy 区分已连接和已完成 hello 对账；普通配置只能在后者生成。
func (m *Module) ReadyForDeploy(nodeID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.conns[nodeID]
	if !c.active() {
		return false
	}
	select {
	case <-c.ready:
		return true
	default:
		return false
	}
}

func (c *conn) active() bool { return c != nil && !c.retired.Load() && c.ctx.Err() == nil }

func (m *Module) isCurrent(c *conn) bool {
	if c == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.conns[c.principal.NodeID] == c && c.active()
}

func (m *Module) onlineIDs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := make([]string, 0, len(m.conns))
	for nodeID, c := range m.conns {
		if c.active() {
			ids = append(ids, nodeID)
		}
	}
	return ids
}

func (m *Module) Handle(t protocol.Type, h MessageHandler) { m.handlers[t] = append(m.handlers[t], h) }
func (m *Module) OnConnect(h ConnectHandler)               { m.onConnect = append(m.onConnect, h) }

func (m *Module) nodeLock(nodeID string) chan struct{} {
	v, _ := m.locks.LoadOrStore(nodeID, make(chan struct{}, 1))
	return v.(chan struct{})
}

func (m *Module) lockNode(ctx context.Context, nodeID string) (func(), error) {
	lock := m.nodeLock(nodeID)
	select {
	case lock <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-lock
			return nil, err
		}
		return func() { <-lock }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// fence 在提交会让凭证失效的变更之前调用，提交并断开旧连接之后再 unlock。
// 减少对正在处理的消息的干扰；正确性由写事务内的 cancelRevoked 保证。
//
// 节点锁空闲说明没有消息在处理，直接取得即可。否则先让当前连接失效并取消其 ctx，中断正在执行的事务，再等处理函数退出。
// 等待有上限：超时后仍继续执行变更，此时可能有另一条旧凭证连接登记。
//
// 不能在写事务中调用：处理函数可能正持有节点锁等待写锁。
func (m *Module) fence(ctx context.Context, nodeID string) (unlock func(), err error) {
	lock := m.nodeLock(nodeID)
	unlock = func() { <-lock }
	select {
	case lock <- struct{}{}:
		return unlock, nil
	default:
	}
	if c := m.current(nodeID); c != nil {
		c.abort()
	}
	t := time.NewTimer(m.timing.fence)
	defer t.Stop()
	select {
	case lock <- struct{}{}:
		return unlock, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.C:
		m.Log.Error("处理函数没有及时退出，不再等待", "node_id", nodeID)
		if m.afterFenceTimeout != nil {
			m.afterFenceTimeout()
		}
		return func() {}, nil
	}
}

// abort 立即中止连接及其正在处理的消息，不发送关闭码。agent 会重连，由鉴权得知凭证是否仍有效，
// 因此即使随后的变更没有提交，也只是多一次重连。
func (c *conn) abort() {
	c.retired.Store(true)
	c.stopWire()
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
	wireCtx, stopWire := context.WithCancel(ctx)
	defer stopWire()
	ctx, cancel := context.WithCancel(wireCtx)
	defer cancel()
	log := m.Log.With("node_id", p.NodeID)
	c := &conn{m: m, principal: p, ws: ws, ctx: ctx, cancel: cancel, wireCtx: wireCtx, stopWire: stopWire, queue: make(chan protocol.Envelope, inboundQueue),
		wake: make(chan struct{}, 1), ready: make(chan struct{}), calls: map[string]chan protocol.Envelope{}, sent: map[string]bool{}}

	if err := c.handshake(); err != nil {
		log.Warn("agent 握手失败", "error", err)
		return
	}
	c.lastMessage.Store(time.Now().UnixMilli())
	// 登记可能在等上一次处理函数退出；此时也要读 socket，及时发现对端已断开。
	readDone := make(chan error, 1)
	go func() {
		err := c.read()
		stopWire()
		readDone <- err
	}()
	if m.beforeRegister != nil {
		m.beforeRegister()
	}
	defer m.unregister(c)
	switch err := m.publish(c); {
	case errors.Is(err, errStopping):
		c.close(websocket.StatusGoingAway, "panel shutting down")
		return
	case errors.Is(err, errCredentialRevoked):
		log.Warn("登记连接前凭证已失效")
		c.close(protocol.CloseCredentialRevoked, "credential revoked")
		return
	case err != nil && c.ctx.Err() != nil:
		log.Debug("登记前连接已结束", "error", err)
		return
	case err != nil:
		log.Error("核对凭证失败", "error", err)
		c.close(websocket.StatusInternalError, "internal error")
		return
	}
	log.Info("节点已连接", "agent_version", c.hello.AgentVersion, "boot_id", c.hello.BootID)
	m.recordEvent(ctx, p.NodeID, protocol.LevelInfo, "node.online", "节点已连接")
	m.publishNode(p.NodeID)

	var wg sync.WaitGroup
	wg.Go(c.process)
	wg.Go(c.sendCommands)
	wg.Go(c.watch)
	err := <-readDone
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

var errStopping = errors.New("面板正在停止")

// publish 在节点锁内确认凭证仍有效，再取代旧连接。
//
// 持锁使旧连接正在处理的那条消息先完成，之后的都被忽略；也使两个握手依次登记：
// 凭证已失效的握手在取代别人之前就被拒绝。
//
// 核对与登记在同一个写事务中，与 RevokeNode 的调用方事务互斥：要么它看得到本连接，要么这里看得到凭证已失效。
func (m *Module) publish(c *conn) error {
	ctx, cancel := context.WithTimeout(c.ctx, m.timing.handler)
	defer cancel()
	defer context.AfterFunc(m.stopping, cancel)()
	unlock, err := m.lockNode(ctx, c.principal.NodeID)
	if err != nil {
		if m.stopping.Err() != nil {
			return errStopping
		}
		return err
	}
	defer unlock()
	return m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if ok, err := credentialActive(ctx, tx, c.principal.CredentialID); err != nil {
			return err
		} else if !ok {
			return errCredentialRevoked
		}
		if m.beforeReplace != nil {
			m.beforeReplace()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !m.register(c) {
			return errStopping
		}
		return nil
	})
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
	if m.current(nodeID) != c {
		return
	}
	// 与下一个连接的登记互斥，避免迟到的离线记录覆盖新连接的状态。
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), m.timing.offline)
	defer cancel()
	defer context.AfterFunc(m.stopping, cancel)()
	unlock, err := m.lockNode(ctx, nodeID)
	if err == nil {
		defer unlock()
	}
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
	defer m.publishNode(nodeID)
	if err != nil {
		m.Log.Error("等待记录离线状态失败", "node_id", nodeID, "error", err)
		return
	}
	if _, err := m.DB.ExecContext(ctx, `UPDATE nodes SET last_seen_at = MAX(COALESCE(last_seen_at, 0), ?) WHERE id = ?`, c.lastMessage.Load(), nodeID); err != nil {
		m.Log.Error("更新最后在线时间失败", "node_id", nodeID, "error", err)
	}
	if err := m.recordOffline(ctx, nodeID); err != nil {
		m.Log.Error("记录离线事件失败", "node_id", nodeID, "error", err)
	}
}

// recordOffline 记录离线事件；节点刚被删除时没有可关联的行，直接跳过。
func (m *Module) recordOffline(ctx context.Context, nodeID string) error {
	var exists int
	err := m.DB.QueryRowContext(ctx, `SELECT 1 FROM nodes WHERE id = ?`, nodeID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return m.RecordEvent(ctx, nodeID, protocol.Event{Level: protocol.LevelWarning, Type: "node.offline", Message: "节点已断开"})
}

// cancelRevoked 必须在作废凭证的写事务中调用，不等待节点锁。
// publish 也持有数据库写锁：已登记的旧连接在这里被取消，尚未登记的旧连接会在校验时被拒绝。
func (m *Module) cancelRevoked(nodeID string, credentials []string) {
	if len(credentials) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.conns[nodeID]
	if c == nil || !slices.Contains(credentials, c.principal.CredentialID) {
		return
	}
	c.retired.Store(true)
	c.cancel()
	// 给提交后的 disconnect 留出发送关闭码的机会。事务回滚或提交后回调迟到时也会断开。
	t := time.AfterFunc(m.timing.closeGrace, c.stopWire)
	context.AfterFunc(c.wireCtx, func() { t.Stop() })
}

// disconnect 断开节点当前的连接，仅当它使用的凭证在 credentials 中：调用可能晚于节点重新接入，不得影响新的连接。
func (m *Module) disconnect(nodeID string, credentials []string, code websocket.StatusCode, reason string) {
	if len(credentials) == 0 {
		return
	}
	if m.beforeDisconnect != nil {
		m.beforeDisconnect()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.conns[nodeID]
	if c == nil || !slices.Contains(credentials, c.principal.CredentialID) {
		return
	}
	delete(m.conns, nodeID)
	c.retired.Store(true)
	if !m.closing {
		m.wg.Go(func() { c.close(code, reason) })
	}
}

func (m *Module) shutdown(sweepDone <-chan struct{}) {
	m.mu.Lock()
	m.closing = true
	for _, c := range m.conns {
		m.wg.Go(func() { c.close(websocket.StatusGoingAway, "panel shutting down") })
	}
	m.mu.Unlock()
	m.stop()
	done := make(chan struct{})
	go func() { m.wg.Wait(); <-sweepDone; close(done) }()
	t := time.NewTimer(m.timing.shutdown)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		m.Log.Error("节点网关停机等待超时；可能有处理函数未响应 ctx 取消")
	}
}

// close 发送关闭码并结束连接；对方没有及时确认时强制断开。
func (c *conn) close(code websocket.StatusCode, reason string) {
	c.retired.Store(true)
	c.closeOnce.Do(func() {
		c.cancel()
		t := time.AfterFunc(c.m.timing.closeGrace, c.stopWire)
		defer t.Stop()
		c.ws.Close(code, reason)
		c.stopWire()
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
		e, err := c.next(c.wireCtx)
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
		// 读循环不能等待：否则收不到 pong 与 Call 的结果，业务繁忙会被误判为断网。
		// 正常的 agent 限制了未确认消息的数量，不会超出；超出时断开，未确认的消息在重连后重发。
		size := int64(len(e.Payload))
		if c.queued.Add(size) > c.m.inboundBytes || !c.enqueue(e) {
			c.m.Log.Warn("节点消息积压过多，断开连接", "node_id", c.principal.NodeID)
			c.close(websocket.StatusTryAgainLater, "too many pending messages")
			return errors.New("消息积压过多")
		}
	}
}

func (c *conn) enqueue(e protocol.Envelope) bool {
	select {
	case c.queue <- e:
		return true
	default:
		return false
	}
}

// process 先对账，再依次处理收到的消息。
func (c *conn) process() {
	unlock, err := c.m.lockNode(c.ctx, c.principal.NodeID)
	if err != nil {
		return
	}
	err = c.reconcile()
	unlock()
	if err != nil {
		if !c.active() {
			return
		}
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
			c.queued.Add(-int64(len(e.Payload)))
			c.handle(e)
		}
	}
}

func (c *conn) reconcile() error {
	for _, h := range c.m.onConnect {
		if !c.active() {
			return errNotCurrent
		}
		err := c.reconcileOne(h)
		if !c.active() {
			return errNotCurrent
		}
		if _, ok := errors.AsType[optionalError](err); ok {
			c.m.Log.Error("非核心模块对账失败", "node_id", c.principal.NodeID, "error", err)
			continue
		}
		if err != nil {
			return err
		}
	}
	return c.ctx.Err()
}

func (c *conn) reconcileOne(h ConnectHandler) error {
	ctx, leave := c.enter("on_connect")
	defer leave()
	if err := guard(func() error { return h(ctx, c.principal.NodeID, c.hello) }); err != nil {
		return err
	}
	return ctx.Err()
}

func (c *conn) handle(e protocol.Envelope) {
	unlock, lockErr := c.m.lockNode(c.ctx, c.principal.NodeID)
	if lockErr != nil {
		return
	}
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
		if t, err = c.openCommand(e.ReplyTo); err == nil && t != "" {
			_, err = c.invoke(e)
		}
	case protocol.TypeHello, protocol.TypeWelcome, protocol.TypeAck:
		log.Warn("忽略不应出现的消息")
	default:
		var handled bool
		handled, err = c.invoke(e)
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
	if c.m.beforeAccept != nil {
		c.m.beforeAccept()
	}
	if err := c.m.saveEvent(c.ctx, c.principal.NodeID, c.principal.CredentialID, e.ID, v); err != nil {
		return false, err
	}
	_, err = c.invoke(e)
	return err == nil, err
}

// handleResult 只接受本节点尚未结束的命令，重复或伪造的结果直接忽略。
func (c *conn) handleResult(e protocol.Envelope) (ack bool, err error) {
	m := c.m
	t, err := c.openCommand(e.ReplyTo)
	if err != nil || t == "" {
		return false, err
	}
	if t == protocol.TypeCredentialRotate {
		return c.handleRotateResult(e)
	}
	status := "succeeded"
	if e.Error != nil {
		status = "failed"
		if e.Error.Code == protocol.ErrExpired {
			status = "expired"
		}
	}
	if t == protocol.TypeInstanceUpgrade && m.upgradeResult != nil {
		ctx, leave := c.enter(string(e.Type))
		defer leave()
		if m.beforeAccept != nil {
			m.beforeAccept()
		}
		if !m.isCurrent(c) || ctx.Err() != nil {
			return false, nil
		}
		if err := m.finishUpgrade(ctx, c.principal.NodeID, c.principal.CredentialID, status, e); err != nil {
			return false, err
		}
	} else {
		if _, err := c.invoke(e); err != nil {
			return false, err
		}
		if m.beforeAccept != nil {
			m.beforeAccept()
		}
		if err := m.acceptResult(c.ctx, c.principal.CredentialID, e.ReplyTo, status, e.Error); err != nil {
			return false, err
		}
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
			if m.beforeAccept != nil {
				m.beforeAccept()
			}
			err = m.storePending(c.ctx, c.principal, e.ReplyTo, r)
		} else {
			err = errInvalidHash
		}
		if err == nil {
			return true, nil
		}
		if errors.Is(err, errStaleResult) {
			m.Log.Warn("忽略已失效连接的凭证更换结果", "node_id", nodeID)
			return false, nil
		}
		if !errors.Is(err, errInvalidHash) && !errors.Is(err, errHashChanged) {
			return false, err
		}
		failure = &protocol.Error{Code: protocol.ErrInvalid, Message: err.Error()}
	}
	return false, m.failRotate(c.ctx, nodeID, e.ReplyTo, "failed", *failure)
}

// scope 是一次处理函数调用，随 ctx 传递。调用期间网关一直持有节点锁。
type scope struct {
	c    *conn
	done atomic.Bool
}

type scopeKey struct{}

// enter 返回交给处理函数的 ctx。须在持有节点锁时调用，并在解锁前调用 leave。
func (c *conn) enter(kind string) (ctx context.Context, leave func()) {
	s := &scope{c: c}
	ctx, stop := c.m.handlerContext(c.ctx, c.principal.NodeID, kind)
	return context.WithValue(ctx, scopeKey{}, s), func() {
		s.done.Store(true)
		stop()
	}
}

func (m *Module) handlerContext(parent context.Context, nodeID, kind string) (context.Context, func()) {
	ctx, cancel := context.WithTimeout(parent, m.timing.handler)
	// 即使连接或停机先取消，超过总时限还不返回也要留下错误日志。
	t := time.AfterFunc(m.timing.handler, func() {
		m.Log.Error("节点处理函数超过总时限，必须响应 ctx 取消", "node_id", nodeID, "type", kind)
	})
	return ctx, func() {
		t.Stop()
		cancel()
	}
}

func (c *conn) invoke(e protocol.Envelope) (bool, error) {
	ctx, leave := c.enter(clip(string(e.Type), 64))
	defer leave()
	return c.m.invoke(ctx, c.principal.NodeID, e)
}

var errNotCurrent = errors.New("消息不是来自节点当前的连接")

// WithCurrentConnection 确认 ctx 所属的连接仍是节点当前的有效连接，再执行 fn；否则返回错误，不执行 fn。
//
// 只能在 Handle、OnConnect 注册的处理函数中同步调用，并使用它收到的 ctx。此时网关已持有节点锁，这里不再加锁，
// 所以可以嵌套。fn 返回之前，新的连接不会登记，也不会有同一节点的其他处理函数运行。
//
// 锁不可重入，处理函数与 fn 中不得等待同一节点的其他消息或新连接，也不得调用吊销、重新接入等操作。
// 这些操作会取消 ctx 并等待 fn 退出，等待有上限；fn 须在使用 ctx 的事务中写库，才能保证失效后不会落地。
func (m *Module) WithCurrentConnection(ctx context.Context, nodeID string, fn func() error) error {
	s, _ := ctx.Value(scopeKey{}).(*scope)
	if s == nil || s.done.Load() || ctx.Err() != nil || s.c.principal.NodeID != nodeID || !m.isCurrent(s.c) {
		return errNotCurrent
	}
	if ok, err := credentialActive(ctx, m.DB, s.c.principal.CredentialID); err != nil {
		return err
	} else if !ok {
		return errNotCurrent
	}
	return fn()
}

// invoke 依次调用处理函数，返回是否有处理函数。
func (m *Module) invoke(ctx context.Context, nodeID string, e protocol.Envelope) (bool, error) {
	hs := m.handlers[e.Type]
	for _, h := range hs {
		if err := ctx.Err(); err != nil {
			return true, err
		}
		if err := guard(func() error { return h(ctx, nodeID, e) }); err != nil {
			return true, err
		}
	}
	return len(hs) > 0, ctx.Err()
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
	// 一条命令处理失败不能挡住其他命令；失败的稍后重试。
	var failed error
	end := func(cmdID, status string, e protocol.Error) {
		failed = errors.Join(failed, m.closeCommand(c.ctx, nodeID, cmdID, status, e))
	}
	for _, cmdID := range b.expired {
		end(cmdID, "expired", expiredError)
	}
	for _, cmdID := range b.superseded {
		end(cmdID, "expired", protocol.Error{Code: protocol.ErrSuperseded, Message: "已被更新的修订取代"})
	}
	for _, cmd := range b.send {
		if m.beforeSend != nil {
			m.beforeSend()
		}
		sealed, err := m.loadPayload(c.ctx, cmd.id)
		if err != nil {
			return errors.Join(failed, err) // 其余命令保持顺序，稍后一起重试
		}
		if sealed == nil {
			continue // 取出后已结束
		}
		payload, err := m.Secrets.Open(payloadContext(cmd.id), sealed)
		if err != nil {
			m.Log.Error("命令内容无法解密", "id", cmd.id, "error", err)
			end(cmd.id, "failed", protocol.Error{Code: protocol.ErrInternal, Message: "面板无法读取命令内容"})
			continue
		}
		if missing := c.missing(cmd.typ, payload); missing != "" {
			end(cmd.id, "failed", protocol.Error{Code: protocol.ErrUnsupported, Message: "节点不支持该操作，请升级 agent（缺少 " + missing + "）"})
			continue
		}
		// 前面的命令可能耗时较久，发送前重新核对有效期，并把剩余时间告诉 agent。0 表示不限，因此不足 1 毫秒也算过期。
		ttl := time.Until(cmd.expiresAt).Milliseconds()
		if ttl <= 0 {
			end(cmd.id, "expired", expiredError)
			continue
		}
		c.mu.Lock()
		c.sent[cmd.id] = true
		c.mu.Unlock()
		if err := c.write(protocol.Envelope{ID: cmd.id, Type: cmd.typ, SentAt: time.Now().UTC(), TTLMillis: ttl, Payload: payload}); err != nil {
			c.stopWire() // 写到一半的连接不能再用；重连后重发
			return err
		}
	}
	if b.more {
		c.wakeSender()
	}
	return failed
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
	if !m.isCurrent(c) {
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
		if m.beforeCallCheck != nil {
			m.beforeCallCheck()
		}
		if !m.isCurrent(c) {
			return none, errOffline
		}
		// 读循环只认连接，凭证可能已失效而连接还没有断开；在这里核对，不让读循环等待。
		if ok, err := credentialActive(ctx, m.DB, c.principal.CredentialID); err != nil {
			return none, err
		} else if !ok || !m.isCurrent(c) {
			return none, errOffline
		}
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
			if _, err := c.m.DB.ExecContext(c.ctx, `UPDATE nodes SET last_seen_at = MAX(COALESCE(last_seen_at, 0), ?) WHERE id = ?`, store.Millis(last), c.principal.NodeID); err != nil && c.ctx.Err() == nil {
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
