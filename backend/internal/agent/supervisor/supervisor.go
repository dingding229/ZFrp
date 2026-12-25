// Package supervisor 管理本机的 frps、frpc 进程：配置切换与回滚、启停、崩溃重启和状态上报。
//
// 每个实例的文件位于 <状态目录>/instances/<实例 ID>/，布局见 docs/agent-protocol.md。
package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

// Options 是构造参数。Emit、Changed 可为空；它们不得长时间阻塞，可以调用 Reports，但不能调用 Execute。
type Options struct {
	Dir     string // agent 状态目录
	Log     *slog.Logger
	HTTP    *http.Client // 下载 frp 用，空则为默认
	Emit    func(protocol.Event)
	Changed func() // 任一实例的上报内容有变化
}

// timing 集中存放等待时间，测试会缩短它们。
type timing struct {
	poll    time.Duration // 运行中的检查周期
	ready   time.Duration // 本地接口可用的期限
	stable  time.Duration // 至少稳定运行多久
	login   time.Duration // 连接方式变化后登录 frps 的期限
	verify  time.Duration
	backoff time.Duration // 崩溃重启的初始间隔
}

var defaultTiming = timing{
	poll: 3 * time.Second, ready: 15 * time.Second, stable: 2 * time.Second,
	login: 30 * time.Second, verify: 15 * time.Second, backoff: time.Second,
}

var idPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

type Supervisor struct {
	Options
	time     timing
	versions *frpbin.Store

	mu        sync.Mutex
	instances map[string]*instance
	graves    map[string]tombstone // tombstones.json 的内容
	runCtx    context.Context      // Run 开始后非空
	wg        sync.WaitGroup

	// fault 只在测试中设置，用于在切换的各个位置模拟断电。
	fault func(point string)
}

// New 读取本地状态，并把上次中断的切换恢复到一致。不启动任何进程。
func New(o Options) (*Supervisor, error) {
	if o.Emit == nil {
		o.Emit = func(protocol.Event) {}
	}
	if o.Changed == nil {
		o.Changed = func() {}
	}
	versions, err := frpbin.New(filepath.Join(o.Dir, "versions"), o.HTTP)
	if err != nil {
		return nil, err
	}
	s := &Supervisor{Options: o, time: defaultTiming, versions: versions,
		instances: map[string]*instance{}, graves: map[string]tombstone{}, fault: func(string) {}}
	if err := readJSON(s.gravesPath(), &s.graves); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("读取墓碑: %w", err)
	}
	if err := os.MkdirAll(s.root(), 0o700); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(s.root())
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), trashPrefix) { // 删除到一半的实例
			if err := os.RemoveAll(filepath.Join(s.root(), e.Name())); err != nil {
				return nil, err
			}
			continue
		}
		if !e.IsDir() || !idPattern.MatchString(e.Name()) {
			continue
		}
		i := s.newInstance(e.Name())
		if t, ok := s.graves[i.id]; ok {
			var st state
			if err := readJSON(i.path("state.json"), &st); err != nil || st.HighestSeq <= t.Seq { // 移除到一半
				if err := os.RemoveAll(i.dir); err != nil {
					return nil, err
				}
				continue
			}
		}
		if err := i.load(); err != nil {
			// 单个实例损坏不影响其他实例；面板发现缺少它后会重新下发。
			o.Log.Error("本地状态无法读取，已跳过该实例", "instance", e.Name(), "error", err)
			continue
		}
		s.instances[i.id] = i
	}
	return s, nil
}

func (s *Supervisor) gravesPath() string { return filepath.Join(s.Dir, "tombstones.json") }

// bury 写入墓碑。seen 是实例当前的最大序号等，实例不存在时为零值。同一命令重复执行直接返回已有的墓碑。
func (s *Supervisor) bury(id, cmdID string, seq int64, seen tombstone) (tombstone, *protocol.Error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buryLocked(id, cmdID, seq, seen)
}

func (s *Supervisor) buryLocked(id, cmdID string, seq int64, seen tombstone) (tombstone, *protocol.Error) {
	old, buried := s.graves[id]
	if buried && old.CommandID == cmdID && old.Seq == seq {
		return old, nil
	}
	if highest := max(old.Seq, seen.Seq); seq <= highest {
		return old, stale("命令序号", seq, highest)
	}
	if seen.Kind == "" {
		seen.Kind = old.Kind
	}
	t := tombstone{Kind: seen.Kind, Seq: seq, Revision: max(old.Revision, seen.Revision), CommandID: cmdID}
	s.graves[id] = t
	if err := writeJSON(s.gravesPath(), s.graves); err != nil {
		if delete(s.graves, id); buried {
			s.graves[id] = old
		}
		return old, internal("写入墓碑", err)
	}
	return t, nil
}

// removeAbsent 处理本机没有的实例：同样留下墓碑，并清除可能存在的损坏目录。
func (s *Supervisor) removeAbsent(id, cmdID string, seq int64) (any, *protocol.Error, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.instances[id] != nil {
		return nil, nil, false
	}
	t, e := s.buryLocked(id, cmdID, seq, tombstone{})
	if e == nil {
		if err := os.RemoveAll(filepath.Join(s.root(), id)); err != nil {
			e = internal("删除实例", err)
		}
	}
	return t.report(id), e, true
}

func (s *Supervisor) root() string { return filepath.Join(s.Dir, "instances") }

// Run 按本地状态启动实例并持续看护，不等待面板。ctx 取消后停止全部 frp 进程再返回。
func (s *Supervisor) Run(ctx context.Context) error {
	s.mu.Lock()
	if s.runCtx != nil {
		s.mu.Unlock()
		return errors.New("supervisor 已在运行")
	}
	s.runCtx = ctx
	for _, i := range s.instances {
		s.watch(i)
	}
	s.mu.Unlock()
	<-ctx.Done()
	// 加锁确保不会再有新实例加入，再等待全部停止。
	s.mu.Lock()
	s.mu.Unlock() //nolint:staticcheck // 仅作同步
	s.wg.Wait()
	return nil
}

// watch 启动实例的看护协程，调用方持有 mu。
func (s *Supervisor) watch(i *instance) {
	if s.runCtx == nil || s.runCtx.Err() != nil {
		return
	}
	ctx := s.runCtx
	s.wg.Go(func() { i.loop(ctx) })
}

// Execute 执行一条面板命令并返回结果；失败时可能同时返回 payload 与错误，两者都应写入 result。
//
//   - 必须在 Run 开始之后调用。ctx 应是 agent 的生命周期，而不是某次连接；断网不应中断执行。
//   - 同一实例的命令由调用方按到达顺序逐条调用，不同实例可以并行。
//   - commandID 用于识别重复命令：已有结果时直接返回，不重复执行。
//   - agent 正在退出时返回 ErrInterrupted，此结果不要持久化，重启后面板会重发该命令。
func (s *Supervisor) Execute(ctx context.Context, commandID string, t protocol.Type, payload json.RawMessage, progress func(stage string)) (any, *protocol.Error) {
	if progress == nil {
		progress = func(string) {}
	}
	var result any
	var e *protocol.Error
	switch t {
	case protocol.TypeInstanceApply:
		result, e = decode(payload, func(p protocol.InstanceApply) (any, *protocol.Error) {
			if err := checkApply(p); err != nil {
				return nil, err
			}
			return s.withInstance(p.InstanceID, p.Seq, &p, func(i *instance) (any, *protocol.Error) {
				return i.apply(ctx, commandID, p, progress)
			})
		})
	case protocol.TypeInstanceControl:
		result, e = decode(payload, func(p protocol.InstanceControl) (any, *protocol.Error) {
			if err := checkTarget(p.InstanceID, p.Seq); err != nil {
				return nil, err
			}
			return s.withInstance(p.InstanceID, p.Seq, nil, func(i *instance) (any, *protocol.Error) {
				return i.control(ctx, commandID, p)
			})
		})
	case protocol.TypeInstanceRemove:
		result, e = decode(payload, func(p protocol.InstanceRemove) (any, *protocol.Error) {
			if err := checkTarget(p.InstanceID, p.Seq); err != nil {
				return nil, err
			}
			if r, e, done := s.removeAbsent(p.InstanceID, commandID, p.Seq); done {
				return r, e
			}
			return s.withInstance(p.InstanceID, p.Seq, nil, func(i *instance) (any, *protocol.Error) {
				return i.remove(commandID, p.Seq)
			})
		})
	default:
		return nil, &protocol.Error{Code: protocol.ErrUnsupported, Message: "不支持的命令 " + string(t)}
	}
	if ctx.Err() != nil && e != nil {
		e = &protocol.Error{Code: protocol.ErrInterrupted, Message: "agent 正在退出"}
	}
	s.Changed()
	return result, e
}

func decode[T any](raw json.RawMessage, fn func(T) (any, *protocol.Error)) (any, *protocol.Error) {
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, invalid("命令内容无法解析")
	}
	return fn(v)
}

func checkTarget(id string, seq int64) *protocol.Error {
	if !idPattern.MatchString(id) {
		return invalid("实例 ID 无效")
	}
	if seq <= 0 {
		return invalid("命令序号无效")
	}
	return nil
}

func checkApply(p protocol.InstanceApply) *protocol.Error {
	if err := checkTarget(p.InstanceID, p.Seq); err != nil {
		return err
	}
	switch {
	case p.Kind != protocol.KindFRPS && p.Kind != protocol.KindFRPC:
		return invalid("实例类型无效")
	case p.Revision <= 0:
		return invalid("修订号无效")
	case p.DesiredState != protocol.DesiredRunning && p.DesiredState != protocol.DesiredStopped:
		return invalid("期望状态无效")
	case !frpbin.ValidVersion(p.Asset.Version):
		return invalid("frp 版本号无效")
	case p.AuthToken == "" || strings.TrimSpace(p.AuthToken) != p.AuthToken:
		return invalid("token 不能为空或含首尾空白") // frp 读取 token 文件时会去掉首尾空白
	case p.Digest != protocol.ConfigDigest(p.Kind, p.Asset.Version, p.Config, p.AuthToken):
		return &protocol.Error{Code: protocol.ErrDigestMismatch, Message: "下发内容与摘要不符"}
	}
	return nil
}

// withInstance 取得实例并独占执行 fn。create 非空时不存在则新建，除非它比墓碑更旧。
func (s *Supervisor) withInstance(id string, seq int64, create *protocol.InstanceApply, fn func(*instance) (any, *protocol.Error)) (any, *protocol.Error) {
	for {
		s.mu.Lock()
		i := s.instances[id]
		if i == nil {
			t := s.graves[id]
			var e *protocol.Error
			switch {
			case seq <= t.Seq:
				e = stale("命令序号", seq, t.Seq)
			case create == nil:
				e = &protocol.Error{Code: protocol.ErrInstanceNotFound, Message: "实例不存在"}
			case create.Revision <= t.Revision:
				e = stale("修订号", create.Revision, t.Revision)
			}
			if e != nil {
				s.mu.Unlock()
				if create != nil {
					return protocol.ApplyResult{Report: t.report(id), Method: "none"}, e
				}
				return t.report(id), e
			}
			i = s.newInstance(id)
			if err := i.create(t); err != nil {
				s.mu.Unlock()
				return nil, internal("创建实例目录", err)
			}
			s.instances[id] = i
			s.watch(i)
		}
		s.mu.Unlock()
		i.op.Lock()
		if i.removed { // 等锁期间被删除，重新取得
			i.op.Unlock()
			continue
		}
		defer i.op.Unlock()
		return fn(i)
	}
}

// Reports 返回全部实例的实际状态，用于 hello 与 instance.status。不会等待执行中的命令。
func (s *Supervisor) Reports() []protocol.InstanceReport {
	s.mu.Lock()
	list := make([]*instance, 0, len(s.instances))
	for _, i := range s.instances {
		list = append(list, i)
	}
	s.mu.Unlock()
	out := make([]protocol.InstanceReport, 0, len(list))
	for _, i := range list {
		out = append(out, i.snapshot())
	}
	slices.SortFunc(out, func(a, b protocol.InstanceReport) int { return strings.Compare(a.InstanceID, b.InstanceID) })
	return out
}

// Admin 是运行中的 frp 进程的本地管理接口，供流量采集使用。
type Admin struct {
	URL      string // http://127.0.0.1:端口
	User     string
	Password string
	Epoch    string
}

// Admin 返回实例的本地管理接口，进程未运行时 ok 为假。端口与口令在每次启动时更换，不要缓存。
func (s *Supervisor) Admin(instanceID string) (a Admin, ok bool) {
	s.mu.Lock()
	i := s.instances[instanceID]
	s.mu.Unlock()
	if i == nil {
		return a, false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.report.State != protocol.StateRunning {
		return a, false
	}
	return Admin{URL: "http://" + i.admin.addr(), User: i.admin.User, Password: i.admin.Password, Epoch: i.report.Epoch}, true
}

// LogPath 返回实例的 frp 日志文件。frp 按天轮转，旧文件在同一目录。
func (s *Supervisor) LogPath(instanceID string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.instances[instanceID]
	if i == nil {
		return "", false
	}
	return i.logPath(), true
}

func invalid(msg string) *protocol.Error {
	return &protocol.Error{Code: protocol.ErrInvalid, Message: msg}
}

func internal(what string, err error) *protocol.Error {
	return &protocol.Error{Code: protocol.ErrInternal, Message: what + ": " + err.Error()}
}
