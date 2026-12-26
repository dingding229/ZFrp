// Package link 负责 agent 与面板的通信：注册、凭证、WebSocket 重连、命令去重和待确认消息。
// 协议见 docs/agent-protocol.md。任何连接状态都不影响正在运行的 frp。
package link

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/agent/state"
)

// ErrOffline 表示当前没有连接到面板。
var ErrOffline = errors.New("未连接到面板")

// CommandFunc 执行一条命令，返回值作为结果的 payload。
//
// 返回 *protocol.Error 时错误码原样上报（可同时返回 payload）；其他错误只写入本地日志，对面板统一为 internal。
// 持久命令的 ctx 在 agent 停止时取消，日志类命令的 ctx 在断线时取消。
//
// 持久命令执行中 agent 重启后，会以相同的命令 ID 再次调用处理函数，由它识别上次的进度，
// 见 docs/agent-protocol.md 的“只执行一次”。ctx 取消后返回的错误不视为最终结果，不会保存。
type CommandFunc func(ctx context.Context, cmd protocol.Envelope, progress func(stage string)) (any, error)

type Options struct {
	Log        *slog.Logger
	Dir        state.Dir
	PanelURL   *url.URL
	EnrollCode string
	Hostname   string
	OS         string
	Arch       string
	Version    string
	BootID     string
}

// timing 集中所有时间参数，测试时缩短。
type timing struct {
	dial, write, hello     time.Duration
	backoffMin, backoffMax time.Duration
	stable                 time.Duration // 连接稳定这么久后重置退避
	rejected, replaced     time.Duration // 凭证被拒或版本不兼容、被新连接取代后的等待
	resend, status         time.Duration // 重发未确认消息、上报全量状态的间隔
	heartbeatOverride      time.Duration
}

var defaultTiming = timing{
	dial: 30 * time.Second, write: 30 * time.Second, hello: protocol.HelloTimeout,
	backoffMin: time.Second, backoffMax: time.Minute, stable: time.Minute,
	rejected: 15 * time.Minute, replaced: time.Minute,
	resend: time.Minute, status: time.Minute,
}

// Link 是与面板的连接。处理函数、能力与状态来源须在 Run 之前注册；发送和取会话的方法可并发调用。
type Link struct {
	opts   Options
	log    *slog.Logger
	dir    state.Dir
	http   *http.Client
	timing timing

	handlers  map[protocol.Type]CommandFunc
	transient map[protocol.Type]TransientCommandFunc
	caps      []string
	reports   func() []protocol.InstanceReport
	hello     func([]protocol.InstanceReport) ([]protocol.InstanceReport, error)
	onAck     func(TrafficSession, string)

	journal *journal
	outbox  *outbox

	identMu  sync.Mutex
	ident    identity
	identErr error // identity.json 无法读取，只停用与面板的连接

	mu            sync.Mutex
	sess          *session
	lastReconnect time.Time
	active        map[string]bool     // 排队或执行中的持久命令
	queues        map[string][]queued // 每个实例一个队列，存在即有协程在处理
	commands      sync.WaitGroup
}

// queued 是等待执行的命令。
type queued struct {
	protocol.Envelope
	deadline time.Time // 按收到时的单调时钟计算；零值表示不过期
}

func New(o Options) (*Link, error) {
	l := &Link{opts: o, log: o.Log, dir: o.Dir, timing: defaultTiming,
		handlers: map[protocol.Type]CommandFunc{}, transient: map[protocol.Type]TransientCommandFunc{}, active: map[string]bool{}, queues: map[string][]queued{},
		reports: func() []protocol.InstanceReport { return nil },
		// 不跟随跳转，避免把注册码或凭证交给其他地址。
		http: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	l.identErr = l.loadIdentity()
	var err error
	if l.journal, err = openJournal(o.Dir.Path("commands.json")); l.journal == nil {
		return nil, err
	} else if err != nil {
		l.log.Error("命令记录有问题，继续运行", "error", err)
	}
	if l.outbox, err = openOutbox(o.Dir, o.Log); err != nil {
		return nil, err
	}
	l.Handle(protocol.TypeCredentialRotate, func(_ context.Context, cmd protocol.Envelope, _ func(string)) (any, error) {
		return l.rotate(cmd)
	})
	return l, nil
}

// Handle 注册命令的处理函数。没有处理函数的命令回复 unsupported。
func (l *Link) Handle(t protocol.Type, h CommandFunc) {
	delete(l.transient, t)
	l.handlers[t] = h
}

// Capability 声明 agent 具备的能力，随 hello 上报。
func (l *Link) Capability(names ...string) { l.caps = append(l.caps, names...) }

// Reports 设置全部实例状态的来源，用于 hello 和每分钟一次的全量上报。
func (l *Link) Reports(f func() []protocol.InstanceReport) { l.reports = f }

// Send 立即发送一条不需要确认的消息，例如状态变化和实时日志；离线时返回 ErrOffline。
func (l *Link) Send(t protocol.Type, payload any) error {
	return l.send(t, "", payload)
}

// Emit 可靠上报一个事件：先写盘，收到确认前会一直重发。
func (l *Link) Emit(e protocol.Event) {
	if err := l.PersistEvent(e); err != nil {
		l.log.Error("保存事件失败", "type", e.Type, "error", err)
	}
}

// PersistEvent provides the outbox write result to consumers with their own
// durable notification counter. A nil error means the event is in the outbox.
func (l *Link) PersistEvent(e protocol.Event) error {
	if e.OccurredAt.IsZero() {
		e.OccurredAt = time.Now().UTC()
	}
	return l.outbox.putEvent(e)
}

// Run 保持连接直到 ctx 取消。只有无法接入时才返回错误。
func (l *Link) Run(ctx context.Context) error {
	defer l.commands.Wait()
	if l.identErr != nil {
		return l.identErr
	}
	if err := l.ensureEnrolled(ctx); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	var wait backoff
	var rejected retryRejected
	for {
		online, err := l.connect(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if online >= l.timing.stable {
			wait = backoff{}
		}
		if online > 0 {
			rejected = retryRejected{}
		}
		var d time.Duration
		var level = slog.LevelWarn
		switch {
		case errors.Is(err, errRotated):
			level = slog.LevelInfo
		case errors.Is(err, errReconnect):
			d, level = wait.next(l.timing), slog.LevelInfo
		case errors.Is(err, errHandshakeUnauthorized):
			d, level = rejected.next(l.timing), slog.LevelError
		case errors.Is(err, errRevoked), errors.Is(err, errVersion):
			d, level = l.timing.rejected, slog.LevelError
		case errors.Is(err, errReplaced):
			d = l.timing.replaced
		default:
			d = wait.next(l.timing)
		}
		l.log.Log(ctx, level, "与面板的连接已断开", "error", err.Error(), "retry_in", d.String())
		if !sleep(ctx, d) {
			return nil
		}
	}
}

// dispatch 处理面板发来的命令，由会话的读循环调用，不得阻塞。
func (l *Link) dispatch(s *session, cmd protocol.Envelope) {
	if !cmd.Type.Durable() {
		s.dispatchTransient(cmd)
		return
	}
	if r := l.journal.result(cmd.ID); r != nil {
		l.log.Debug("命令已执行过，返回保存的结果", "id", cmd.ID)
		s.goSend(*r)
		return
	}
	if l.handlers[cmd.Type] == nil {
		s.goSend(unsupported(cmd))
		return
	}
	key := instanceOf(cmd)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.active[cmd.ID] {
		return // 执行完会回复一次
	}
	l.active[cmd.ID] = true
	pending, running := l.queues[key]
	q := queued{Envelope: cmd}
	if cmd.TTLMillis > 0 {
		q.deadline = time.Now().Add(time.Duration(cmd.TTLMillis) * time.Millisecond)
	}
	l.queues[key] = append(pending, q)
	if !running {
		// 命令属于 agent 而不是某次连接：断线不会中止它。
		ctx := s.agentCtx
		l.commands.Go(func() { l.work(ctx, key) })
	}
}

// work 依次执行同一实例的命令。
func (l *Link) work(ctx context.Context, key string) {
	for {
		l.mu.Lock()
		q := l.queues[key]
		if len(q) == 0 {
			delete(l.queues, key)
			l.mu.Unlock()
			return
		}
		cmd := q[0]
		l.queues[key] = q[1:]
		l.mu.Unlock()

		l.execute(ctx, cmd)

		l.mu.Lock()
		delete(l.active, cmd.ID)
		l.mu.Unlock()
	}
}

func (l *Link) execute(ctx context.Context, cmd queued) {
	if ctx.Err() != nil {
		return // 尚未开始，重启后面板会重发
	}
	// dispatch 查询记录与登记排队之间，同一命令可能刚好执行完，这里再查一次。
	if r := l.journal.result(cmd.ID); r != nil {
		l.reply(*r)
		return
	}
	var r protocol.Envelope
	if !cmd.deadline.IsZero() && !time.Now().Before(cmd.deadline) {
		// 与其他结果一样先保存：此后重发的命令带有重新计算的有效期，也不会再执行。
		r = newResult(cmd.ID, nil, &protocol.Error{Code: protocol.ErrExpired, Message: "命令在开始执行前已过期"})
	} else {
		var err error
		if r, err = l.call(ctx, cmd.Envelope); err != nil && ctx.Err() != nil {
			return // 被停止打断，不是最终结果；重启后面板会重发，由处理函数继续
		}
	}
	// 写盘后才发送：先发送的话，若随后崩溃，重发的命令会被再次执行。
	for {
		err := l.journal.save(cmd.ID, r)
		if err == nil {
			break
		}
		l.log.Error("保存命令结果失败，稍后重试", "id", cmd.ID, "error", err)
		if !sleep(ctx, l.timing.resend) {
			return
		}
	}
	l.reply(r)
}

// call 执行处理函数并组装结果，处理函数 panic 时不影响其他实例。
func (l *Link) call(ctx context.Context, cmd protocol.Envelope) (r protocol.Envelope, err error) {
	defer func() {
		if v := recover(); v != nil {
			l.log.Error("执行命令时发生 panic", "id", cmd.ID, "type", cmd.Type, "panic", v)
			err = fmt.Errorf("panic: %v", v)
			r = newResult(cmd.ID, nil, &protocol.Error{Code: protocol.ErrInternal, Message: "agent 内部错误，详见设备上的日志"})
		}
	}()
	payload, err := l.handlers[cmd.Type](ctx, cmd, func(stage string) {
		if err := l.send(protocol.TypeProgress, cmd.ID, protocol.Progress{Stage: stage}); err != nil {
			l.log.Debug("上报进度失败", "id", cmd.ID, "error", err)
		}
	})
	if err == nil {
		return newResult(cmd.ID, payload, nil), nil
	}
	pe, ok := errors.AsType[*protocol.Error](err)
	if !ok {
		l.log.Error("执行命令失败", "id", cmd.ID, "type", cmd.Type, "error", err)
		pe = &protocol.Error{Code: protocol.ErrInternal, Message: "agent 内部错误，详见设备上的日志"}
	}
	return newResult(cmd.ID, payload, pe), err
}

// reply 尽力发送结果；离线时不缓存，面板重连后会重发命令并得到保存的结果。
func (l *Link) reply(r protocol.Envelope) {
	if err := l.sendEnvelope(r); err != nil {
		l.log.Debug("暂时无法回复结果", "id", r.ReplyTo, "error", err)
	}
}

func unsupported(cmd protocol.Envelope) protocol.Envelope {
	return newResult(cmd.ID, nil, &protocol.Error{Code: protocol.ErrUnsupported, Message: "agent 不支持 " + string(cmd.Type)})
}

// instanceOf 取命令所属的实例，作为串行执行的依据。
func instanceOf(cmd protocol.Envelope) string {
	v, err := protocol.Decode[struct {
		InstanceID string `json:"instance_id"`
		Apply      struct {
			InstanceID string `json:"instance_id"`
		} `json:"apply"`
	}](cmd)
	if err != nil {
		return ""
	}
	if v.InstanceID != "" {
		return v.InstanceID
	}
	return v.Apply.InstanceID
}

// instanceReports 返回全部实例状态，并为 frps 补上流量流的 ID：面板只在 hello 中据此更换当前流。
// 取不到流 ID 只影响流量统计，不妨碍接入。
func (l *Link) instanceReports() []protocol.InstanceReport {
	return append([]protocol.InstanceReport{}, l.reports()...)
}

func (l *Link) capabilities() []string {
	caps := slices.Clone(l.caps)
	slices.Sort(caps)
	return append([]string{}, slices.Compact(caps)...)
}
