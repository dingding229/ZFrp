// Package node 管理节点、注册码、凭证，以及与 agent 的连接。数据表：nodes、node_credentials、enrollments、node_commands、node_events。
package node

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/settings"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

type Node struct {
	ID           string
	Name         string
	Role         string // frps、frpc、hybrid
	OS           string
	Arch         string
	AgentVersion string
	Capabilities []string
	Online       bool
	LastSeenAt   *time.Time
}

type Service interface {
	Get(ctx context.Context, id string) (Node, error)
	List(ctx context.Context) ([]Node, error)
}

// TransactionalLookup reads nodes on the caller’s connection.
type TransactionalLookup interface {
	GetInTx(ctx context.Context, q store.Querier, id string) (Node, error)
}

type (
	// MessageHandler 处理 agent 主动上报的消息；返回 nil 后网关才会对需要确认的消息回 ack。
	//
	// 同一节点的消息依次处理，不同节点并行。消息可能重复送达，处理函数必须幂等。返回错误表示暂时无法处理：
	// 事件、样本与命令结果稍后会再次送达；内容无效、重试也没用的消息应自行记录日志并返回 nil。
	// 消息内容来自 agent，使用其中的 instance_id 前须核对该实例属于 nodeID。
	//
	// 处理函数有 30 秒总时限，必须响应 ctx 取消并及时返回，不得等同一节点的新连接或其他消息。
	// 写库须使用收到的 ctx，并放在 DB.Tx 中：凭证失效时网关会取消 ctx，未提交的事务随之作废，失效连接的消息就不会落地。
	// 不要用 context.WithoutCancel 等方式绕开取消。调用期间网关持有该节点的锁，见 Module.WithCurrentConnection。
	MessageHandler func(ctx context.Context, nodeID string, e protocol.Envelope) error
	// ConnectHandler 在握手完成后调用，用于按上报的实际状态对账。返回后才开始发送排队的命令；
	// 返回错误会断开连接，agent 退避后重连再次对账。非核心模块应以 Optional 包装后注册。
	// 与 MessageHandler 一样，必须响应收到的 ctx 的取消与总时限，写库须使用该 ctx 与事务。
	ConnectHandler func(ctx context.Context, nodeID string, h protocol.Hello) error
)

type optionalError struct{ error }

// Optional 包装非核心模块（如流量统计）的对账：失败或 panic 只记录日志，不断开节点，也不影响其他模块。
// 处理函数须响应 ctx 取消；超时也视作一次可选失败。
func Optional(h ConnectHandler) ConnectHandler {
	return func(ctx context.Context, nodeID string, hello protocol.Hello) error {
		if err := guard(func() error { return h(ctx, nodeID, hello) }); err != nil {
			return optionalError{err}
		}
		if err := ctx.Err(); err != nil {
			return optionalError{err}
		}
		return nil
	}
}

// Gateway 是其他模块与 agent 通信的唯一入口。
type Gateway interface {
	Online(nodeID string) bool
	// Enqueue 持久化命令并在提交后发送；离线时保留到重连。返回命令 ID。
	// 结果以 TypeResult 或 TypeProgress 交给 Handle 注册的处理函数，ReplyTo 为命令 ID。
	//
	// 每条命令最终都有一个 TypeResult。没有送达就结束的命令由面板生成结果，错误码为 superseded、expired 或 unsupported。
	Enqueue(ctx context.Context, q store.Querier, nodeID string, t protocol.Type, payload any) (string, error)
	// Call 发送一次性命令并等待结果，不落库；离线时立即返回错误。用于查日志等只读操作。
	// agent 返回的错误为 *protocol.Error。ctx 没有期限时最多等待 30 秒。
	Call(ctx context.Context, nodeID string, t protocol.Type, payload any) (protocol.Envelope, error)
	// Handle、OnConnect 只能在启动阶段调用；同一类型可注册多个处理函数。
	Handle(t protocol.Type, h MessageHandler)
	OnConnect(h ConnectHandler)
}

// UpgradeResultHandler 写入实例侧终态；返回的通知只在命令和实例事务提交后调用。
type UpgradeResultHandler func(context.Context, store.Querier, string, protocol.Envelope) (func(), error)

type Deps struct {
	Log         *slog.Logger
	DB          *store.DB
	Secrets     *secret.Box
	Bus         *events.Bus
	Audit       auth.Auditor
	Settings    settings.Service
	AgentBinDir string // 各平台 agent 程序所在目录，可为空
}

// timing 集中所有时间参数，测试时缩短。
type timing struct {
	hello      time.Duration
	heartbeat  time.Duration // 三个周期没有消息即离线
	write      time.Duration
	probe      time.Duration // 判断被取代的旧连接是否仍存活
	offline    time.Duration // 等待节点锁并保存离线记录
	closeGrace time.Duration // 等待对方确认关闭
	retry      time.Duration // 处理函数暂时失败后，重新向 agent 索取结果的间隔
	call       time.Duration
	sweep      time.Duration
	handler    time.Duration // 一次对账回调或处理一条消息的时限
	shutdown   time.Duration // 等待连接处理退出的上限
	fence      time.Duration // 让凭证失效之前，等待在途处理函数退出的上限
}

// DefaultCommandResultRetry is the delay before requesting a saved result again after a handler error.
const DefaultCommandResultRetry = 30 * time.Second

var defaultTiming = timing{
	hello: protocol.HelloTimeout, heartbeat: 15 * time.Second, write: 30 * time.Second, probe: 3 * time.Second,
	offline: 30 * time.Second, closeGrace: 2 * time.Second, retry: DefaultCommandResultRetry, call: 30 * time.Second, sweep: 5 * time.Minute, fence: 5 * time.Second, handler: handlerTimeout, shutdown: handlerTimeout + 5*time.Second,
}

type Module struct {
	Deps
	timing        timing
	handlers      map[protocol.Type][]MessageHandler
	onConnect     []ConnectHandler
	upgradeResult UpgradeResultHandler
	binaries      binaries

	mu           sync.Mutex
	conns        map[string]*conn // 每个节点当前有效的连接
	closing      bool
	wg           sync.WaitGroup // 所有连接的处理协程
	locks        sync.Map       // 节点 ID → chan struct{}，保证同一节点的处理函数依次执行
	inboundBytes int64
	flushes      chan struct{} // 限制同时等待写锁的协程，给其他请求留出数据库连接

	stopping context.Context // 面板停止时取消，用于中断尚未完成的握手
	stop     context.CancelFunc

	// 仅供测试：在关键步骤之间插入操作，使竞争确定性地发生。
	beforeRegister    func() // 握手通过之后、登记连接之前
	beforeReplace     func() // 登记事务中核对凭证之后、取代旧连接之前
	beforeAccept      func() // 结果或事件通过初步检查之后、写库之前
	afterFenceTimeout func() // 等旧处理函数超时、开始作废事务前
	beforeDisconnect  func() // 作废事务提交后、发送关闭码前
	beforeCallCheck   func() // 一次性结果进入缓冲后、校验连接和凭证前
	beforeSend        func() // 取出命令之后、发送之前
}

var (
	_ Service                    = (*Module)(nil)
	_ Gateway                    = (*Module)(nil)
	_ httpapi.AgentAuthenticator = (*Module)(nil)
)

func New(d Deps) *Module {
	m := &Module{Deps: d, timing: defaultTiming, handlers: map[protocol.Type][]MessageHandler{},
		conns: map[string]*conn{}, flushes: make(chan struct{}, 2), binaries: binaries{dir: d.AgentBinDir}, inboundBytes: inboundBytes}
	m.stopping, m.stop = context.WithCancel(context.Background())
	return m
}

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /nodes", httpapi.Admin, m.handleList)
	r.Handle("GET /nodes/{id}", httpapi.Admin, m.handleGet)
	r.Handle("PATCH /nodes/{id}", httpapi.Admin, m.handleUpdate)
	r.Handle("DELETE /nodes/{id}", httpapi.Admin, m.handleDelete)
	r.Handle("POST /nodes/{id}/credential/revoke", httpapi.Admin, m.handleRevoke)
	r.Handle("POST /nodes/{id}/credential/rotate", httpapi.Admin, m.handleRotate)
	r.Handle("GET /enrollments", httpapi.Admin, m.handleListEnrollments)
	r.Handle("POST /enrollments", httpapi.Admin, m.handleCreateEnrollment)
	r.Handle("DELETE /enrollments/{id}", httpapi.Admin, m.handleDeleteEnrollment)
	r.Handle("GET /events", httpapi.Admin, m.handleListEvents)

	r.Handle("POST /agent/enroll", httpapi.Public, m.handleEnroll, httpapi.WithMaxBody(16<<10))
	r.Handle("GET /agent/ws", httpapi.Agent, m.handleConnect)
	r.Handle("GET /agent/install.sh", httpapi.Public, m.handleInstallScript)
	r.Handle("GET /agent/download/{os}/{arch}", httpapi.Public, m.handleDownload)
}

// Run 定期清理过期数据；ctx 取消后断开全部节点并有界等待处理结束。
func (m *Module) Run(ctx context.Context) error {
	sweepDone := make(chan struct{})
	go func() {
		defer close(sweepDone)
		t := time.NewTicker(m.timing.sweep)
		defer t.Stop()
		for ctx.Err() == nil {
			m.sweep(ctx)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	<-ctx.Done()
	m.shutdown(sweepDone)
	return nil
}
