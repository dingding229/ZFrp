package link

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/id"
)

var (
	errRevoked               = errors.New("节点凭证无效或已被吊销；如需恢复，请在面板为该节点创建新的注册码并重新运行安装命令")
	errHandshakeUnauthorized = fmt.Errorf("%w", errRevoked)
	errVersion               = errors.New("面板与 agent 的协议版本不兼容，请升级较旧的一方")
	errReplaced              = errors.New("同一节点凭证在别处建立了连接；如果反复出现，说明凭证被复制到了多台设备")
	errRotated               = errors.New("使用新凭证重新连接")
)

const (
	maxQueries     = 4    // 同时执行的日志查询
	waitingQueries = 32   // 执行中与等待中的日志查询，超出时立即回复繁忙
	transientQueue = 64   // 排队的订阅与退订
	maxReplies     = 1024 // 等待写出的回复
)

// session 是一次已完成握手的连接。
type session struct {
	l        *Link
	conn     *websocket.Conn
	ctx      context.Context // 断线即取消
	agentCtx context.Context // agent 停止才取消
	cancel   context.CancelCauseFunc
	started  time.Time
	streams  map[string]string // immutable snapshot of the actual hello
	subs     chan protocol.Envelope
	queries  chan struct{}
	waiting  chan struct{}
	replies  chan struct{}
	wg       sync.WaitGroup
}

// connect 建立一次连接并服务到断开，返回在线时长与断开原因。
func (l *Link) connect(ctx context.Context) (time.Duration, error) {
	online, err := time.Duration(0), errRevoked
	ident := l.identity()
	explicitRevocation := false
	for _, secret := range ident.candidates() {
		var conn *websocket.Conn
		if conn, err = l.dial(ctx, ident.NodeID+"."+secret); err != nil {
			if errors.Is(err, errRevoked) {
				continue
			}
			return 0, err
		}
		// 鉴权通过后凭证仍可能在握手中或登记时被判为失效，例如新凭证刚好启用，同样要试下一个。
		if online, err = l.serve(ctx, conn, secret); !errors.Is(err, errRevoked) {
			return online, err
		}
		explicitRevocation = true
	}
	if explicitRevocation {
		return online, errRevoked
	}
	return online, err
}

func (l *Link) dial(ctx context.Context, credential string) (*websocket.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, l.timing.dial)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, l.opts.PanelURL.JoinPath(protocol.ConnectPath).String(), &websocket.DialOptions{
		HTTPClient: l.http, HTTPHeader: http.Header{"Authorization": {"Bearer " + credential}}})
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return nil, errHandshakeUnauthorized
		}
		return nil, fmt.Errorf("连接面板: %w", err)
	}
	conn.SetReadLimit(protocol.MaxMessageBytes)
	return conn, nil
}

func (l *Link) serve(agentCtx context.Context, conn *websocket.Conn, secret string) (time.Duration, error) {
	ctx, cancel := context.WithCancelCause(agentCtx)
	s := &session{l: l, conn: conn, ctx: ctx, agentCtx: agentCtx, cancel: cancel,
		subs: make(chan protocol.Envelope, transientQueue), queries: make(chan struct{}, maxQueries),
		waiting: make(chan struct{}, waitingQueries), replies: make(chan struct{}, maxReplies)}
	defer conn.CloseNow()
	defer cancel(nil)

	w, err := s.handshake()
	if err != nil {
		return 0, closeReason(err)
	}
	if err := l.promote(secret); err != nil {
		return 0, fmt.Errorf("保存节点凭证: %w", err)
	}
	l.log.Info("已连接面板", "node_id", w.NodeID, "protocol", w.Protocol)

	s.started = time.Now()
	l.outbox.reconnected()
	l.mu.Lock()
	l.sess = s
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		l.sess = nil
		l.mu.Unlock()
		cancel(nil)
		conn.CloseNow()
		s.wg.Wait()
	}()

	hb := time.Duration(w.HeartbeatSeconds) * time.Second
	if l.timing.heartbeatOverride > 0 {
		hb = l.timing.heartbeatOverride
	}
	s.wg.Go(func() { s.heartbeat(max(hb, time.Millisecond)) })
	s.wg.Go(s.flushOutbox)
	s.wg.Go(s.reportStatus)
	s.wg.Go(s.runSubscriptions)

	err = s.read()
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	return time.Since(s.started), closeReason(err)
}

func (s *session) handshake() (protocol.Welcome, error) {
	o := s.l.opts
	var none protocol.Welcome
	reports := s.l.helloReports()
	hello, err := protocol.NewEnvelope(id.New("msg"), protocol.TypeHello, "", protocol.Hello{
		ProtocolMin: protocol.MinVersion, ProtocolMax: protocol.MaxVersion, AgentVersion: o.Version,
		Hostname: o.Hostname, OS: o.OS, Arch: o.Arch, BootID: o.BootID,
		Capabilities: s.l.capabilities(), Instances: reports})
	if err != nil {
		return none, err
	}
	if err := s.write(hello); err != nil {
		return none, err
	}
	ctx, cancel := context.WithTimeout(s.ctx, s.l.timing.hello)
	defer cancel()
	e, err := s.next(ctx)
	if err != nil {
		return none, err
	}
	if e.Type != protocol.TypeWelcome {
		return none, fmt.Errorf("面板的第一条消息应为 welcome，实际为 %s", e.Type)
	}
	w, err := protocol.Decode[protocol.Welcome](e)
	if err != nil {
		return none, err
	}
	if w.Protocol < protocol.MinVersion || w.Protocol > protocol.MaxVersion {
		return none, fmt.Errorf("%w：面板选择了版本 %d，本机支持 %d-%d", errVersion, w.Protocol, protocol.MinVersion, protocol.MaxVersion)
	}
	s.streams = make(map[string]string)
	for _, report := range reports {
		if report.Kind == protocol.KindFRPS && report.StreamID != "" {
			s.streams[report.InstanceID] = report.StreamID
		}
	}
	return w, nil
}

// closeReason 把关闭码转换为对应的错误。
func closeReason(err error) error {
	reason := ""
	if ce, ok := errors.AsType[websocket.CloseError](err); ok {
		reason = ce.Reason
	}
	switch websocket.CloseStatus(err) {
	case protocol.CloseCredentialRevoked:
		return errRevoked
	case protocol.CloseReplaced:
		return errReplaced
	case protocol.CloseVersionUnsupported:
		return fmt.Errorf("%w（%s）", errVersion, reason)
	}
	return err
}

func (s *session) next(ctx context.Context) (protocol.Envelope, error) {
	typ, raw, err := s.conn.Read(ctx)
	if err != nil {
		return protocol.Envelope{}, err
	}
	e, err := protocol.ParseEnvelope(raw)
	if typ != websocket.MessageText || err != nil {
		s.conn.Close(protocol.CloseProtocolError, "invalid message")
		return e, fmt.Errorf("面板发来无效消息: %w", errors.Join(err))
	}
	return e, nil
}

func (s *session) read() error {
	for {
		e, err := s.next(s.ctx)
		if err != nil {
			return err
		}
		switch {
		case e.Type == protocol.TypeAck:
			s.acked(e.ReplyTo)
		case e.Type.IsCommand():
			s.l.dispatch(s, e)
		case e.ReplyTo == "" && e.Type != protocol.TypeWelcome:
			// 较新的面板可能发来不认识的命令。
			s.l.log.Warn("收到未知消息", "type", e.Type)
			s.goSend(unsupported(e))
		default:
			s.l.log.Debug("忽略消息", "type", e.Type)
		}
	}
}

func (s *session) acked(msgID string) {
	next := s.l.identity().Next
	if next != nil && !next.Confirmed {
		if r := s.l.journal.result(next.CommandID); r != nil && r.ID == msgID {
			err := s.l.updateIdentity(func(i *identity) {
				n := *i.Next
				n.Confirmed = true
				i.Next = &n
			})
			if err != nil {
				// 面板只确认一次：断开重连后它会重发更换命令，从而再次确认。
				s.cancel(fmt.Errorf("保存新凭证状态: %w", err))
				return
			}
			s.cancel(errRotated)
			return
		}
	}
	if !s.l.outbox.ack(msgID) && msgID != "" && s.l.onAck != nil {
		s.l.onAck(TrafficSession{s}, msgID)
	}
}

// dispatchTransient 处理日志类命令：不落盘、不重发，断线即取消。
func (s *session) dispatchTransient(cmd protocol.Envelope) {
	if s.l.handlers[cmd.Type] == nil && s.l.transient[cmd.Type] == nil {
		s.goSend(unsupported(cmd))
		return
	}
	if cmd.Type != protocol.TypeLogsQuery {
		select {
		case s.subs <- cmd: // 订阅与退订必须按顺序处理
		default:
			s.goSend(busy(cmd))
		}
		return
	}
	select {
	case s.waiting <- struct{}{}:
	default:
		s.goSend(busy(cmd))
		return
	}
	s.wg.Go(func() {
		defer func() { <-s.waiting }()
		select {
		case s.queries <- struct{}{}:
			defer func() { <-s.queries }()
		case <-s.ctx.Done():
			return
		}
		s.runTransient(cmd)
	})
}

func busy(cmd protocol.Envelope) protocol.Envelope {
	return newResult(cmd.ID, nil, &protocol.Error{Code: protocol.ErrInternal, Message: "agent 繁忙，请稍后重试"})
}

func (s *session) runSubscriptions() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case cmd := <-s.subs:
			s.runTransient(cmd)
		}
	}
}

func (s *session) heartbeat(every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
		s.trySend(s.l.envelope(protocol.TypeHeartbeat, protocol.Heartbeat{UptimeSeconds: int64(time.Since(s.started).Seconds())}))
		ctx, cancel := context.WithTimeout(s.ctx, max(every, 5*time.Second))
		err := s.conn.Ping(ctx)
		cancel()
		if err != nil {
			s.cancel(fmt.Errorf("面板没有响应: %w", err))
			return
		}
	}
}

func (s *session) flushOutbox() {
	t := time.NewTicker(s.l.timing.resend)
	defer t.Stop()
	for {
		for _, e := range s.l.outbox.due(s.l.timing.resend) {
			if err := s.write(e); err != nil {
				return
			}
		}
		select {
		case <-s.ctx.Done():
			return
		case <-s.l.outbox.wake:
		case <-t.C:
		}
	}
}

func (s *session) reportStatus() {
	t := time.NewTicker(s.l.timing.status)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			s.trySend(s.l.envelope(protocol.TypeInstanceStatus, protocol.InstanceStatus{Instances: s.l.instanceReports(), Full: true}))
		}
	}
}

// goSend 供读循环使用，不阻塞。面板只发不收时回复会堆积，超过上限即断开，重连后由面板重发命令。
func (s *session) goSend(e protocol.Envelope) {
	select {
	case s.replies <- struct{}{}:
	default:
		s.cancel(errors.New("等待发送的回复过多"))
		return
	}
	s.wg.Go(func() {
		defer func() { <-s.replies }()
		s.trySend(e)
	})
}

func (s *session) trySend(e protocol.Envelope) {
	if err := s.write(e); err != nil && s.ctx.Err() == nil {
		s.l.log.Warn("发送消息失败", "type", e.Type, "error", err)
	}
}

func (s *session) write(e protocol.Envelope) error {
	_, err := s.writeContext(s.ctx, e)
	return err
}

// writeContext reports whether the original frame, not an oversized-result fallback, was written.
func (s *session) writeContext(caller context.Context, e protocol.Envelope) (bool, error) {
	ctx, cancel := context.WithTimeout(caller, s.l.timing.write)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	if err := s.ctx.Err(); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	raw, err := json.Marshal(e)
	if err != nil {
		return false, err
	}
	original := len(raw) <= protocol.MaxMessageBytes
	if !original {
		if e.Type != protocol.TypeResult {
			return false, fmt.Errorf("%s 消息过大", e.Type)
		}
		if raw, err = json.Marshal(newResult(e.ReplyTo, nil, &protocol.Error{Code: protocol.ErrInternal, Message: "结果过大，无法上传"})); err != nil {
			return false, err
		}
	}
	if err := s.conn.Write(ctx, websocket.MessageText, raw); err != nil {
		return false, err
	}
	return original, nil
}

func (l *Link) envelope(t protocol.Type, payload any) protocol.Envelope {
	e, err := protocol.NewEnvelope(id.New("msg"), t, "", payload)
	if err != nil {
		l.log.Error("组装消息失败", "type", t, "error", err)
	}
	return e
}

func (l *Link) send(t protocol.Type, replyTo string, payload any) error {
	e, err := protocol.NewEnvelope(id.New("msg"), t, replyTo, payload)
	if err != nil {
		return err
	}
	return l.sendEnvelope(e)
}

func (l *Link) sendEnvelope(e protocol.Envelope) error {
	l.mu.Lock()
	s := l.sess
	l.mu.Unlock()
	if s == nil {
		return ErrOffline
	}
	return s.write(e)
}
