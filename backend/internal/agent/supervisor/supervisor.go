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
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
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
	poll          time.Duration // 运行中的检查周期
	ready         time.Duration // 本地接口可用的期限
	upgradeStable time.Duration // 升级观察期，长于普通下发
	stable        time.Duration // 至少稳定运行多久
	login         time.Duration // 连接方式变化后登录 frps 的期限
	verify        time.Duration
	backoff       time.Duration // 崩溃重启的初始间隔
	term          time.Duration // 请求退出后等待多久再强制结束
	kill          time.Duration // 强制结束后最多等待多久
}

var defaultTiming = timing{
	poll: 3 * time.Second, ready: 15 * time.Second, stable: 2 * time.Second, upgradeStable: 8 * time.Second,
	login: 30 * time.Second, verify: 15 * time.Second, backoff: time.Second,
	term: 5 * time.Second, kill: 5 * time.Second,
}

const quarantinePrefix = ".quarantine-"

const unknownSequence = "无法确定本地实例的命令序号，已保留旧目录；只能重新下发或移除"

var idPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

type Supervisor struct {
	Options
	time        timing
	versions    *frpbin.Store
	upgradeSlot chan struct{}

	mu        sync.Mutex
	instances map[string]*instance
	graves    map[string]tombstone // tombstones.json 的内容
	unknown   map[string]bool      // 磁盘目录的序号无法验证，不启动
	doubt     map[string]bool      // 这些实例的墓碑写入出错，磁盘上可能是新内容也可能是旧内容
	started   chan struct{}        // Run 完成初始看护登记后关闭
	runCtx    context.Context      // Run 开始后非空
	wg        sync.WaitGroup

	// 以下只在测试中替换。
	fault    func(point string) error // 在切换的各个位置模拟断电或读写失败
	signal   func(*process, syscall.Signal)
	pickPort func(used func(int) bool) (int, error)
	ready    func(context.Context, endpoint, protocol.Kind) bool
	reload   func(context.Context, endpoint) error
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
		instances: map[string]*instance{}, unknown: map[string]bool{}, doubt: map[string]bool{},
		started: make(chan struct{}), upgradeSlot: make(chan struct{}, 1),
		fault:    func(string) error { return nil },
		signal:   func(p *process, sig syscall.Signal) { _ = p.cmd.Process.Signal(sig) },
		pickPort: freePort,
		ready:    func(ctx context.Context, e endpoint, k protocol.Kind) bool { return e.ready(ctx, k) },
		reload:   func(ctx context.Context, e endpoint) error { return e.reload(ctx) }}
	// Initialize Go's cached local zone while the agent starts, so the
	// fallback remains the agent's original local timezone.
	_ = time.Local.String()
	graves, err := s.readGraves()
	if err != nil {
		return nil, fmt.Errorf("读取墓碑: %w", err)
	}
	s.graves = graves
	if err := os.MkdirAll(s.root(), 0o700); err != nil {
		return nil, err
	}
	// 所有墓碑（含已经 done 的）用相同规则判断目录能否清理、启动。
	skip := map[string]bool{}
	for id, t := range s.graves {
		if !idPattern.MatchString(id) {
			continue
		}
		seq, present, err := s.diskSeq(id)
		if err != nil {
			skip[id], s.unknown[id] = true, true
			o.Log.Error(unknownSequence, "instance", id, "error", err)
			continue
		}
		if present && seq > t.Seq {
			continue
		}
		skip[id] = true // 即使清理遇到错误，也不能启动残留目录。
		if t.Stage == stageRemoving {
			if err := s.purge(id); err != nil {
				o.Log.Error("移除实例没有完成，该实例不会启动", "instance", id, "error", err)
			}
		} else if present {
			if err := s.discardInstanceDir(id); err != nil {
				o.Log.Warn("残留目录无法删除", "instance", id, "error", err)
			}
		}
	}
	entries, err := os.ReadDir(s.root())
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), trashPrefix) || strings.HasPrefix(e.Name(), createPrefix) {
			if err := os.RemoveAll(filepath.Join(s.root(), e.Name())); err != nil {
				o.Log.Warn("残留目录无法删除", "path", e.Name(), "error", err)
			}
			continue
		}
		if !e.IsDir() || !idPattern.MatchString(e.Name()) {
			continue
		}
		if skip[e.Name()] {
			continue
		}
		i := s.newInstance(e.Name())
		if _, _, err := s.diskSeq(i.id); err != nil {
			s.unknown[i.id] = true
			o.Log.Error(unknownSequence, "instance", i.id, "error", err)
			continue
		}
		if err := i.load(); err != nil {
			s.unknown[i.id] = true
			o.Log.Error(unknownSequence, "instance", i.id, "error", err)
			continue
		}
		s.instances[i.id] = i
	}
	return s, nil
}

func (s *Supervisor) gravesPath() string { return filepath.Join(s.Dir, "tombstones.json") }

func (s *Supervisor) readGraves() (map[string]tombstone, error) {
	var graves map[string]tombstone
	if err := readJSON(s.gravesPath(), &graves); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if graves == nil {
		graves = map[string]tombstone{} // 兼容文件不存在或内容为 null。
	}
	return graves, nil
}

// diskSeq 区分目录不存在、序号可比较和序号未知。显式的 0 是新建实例的合法水位，缺字段和 null 不是。
func (s *Supervisor) diskSeq(id string) (seq int64, present bool, err error) {
	dir := filepath.Join(s.root(), id)
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, true, err
	}
	if !info.IsDir() {
		return 0, true, errors.New("实例路径不是目录")
	}
	var disk struct {
		state
		Seq *int64 `json:"highest_seq"`
	}
	if err := readJSON(filepath.Join(dir, "state.json"), &disk); err != nil {
		return 0, true, err
	}
	if disk.Seq == nil || *disk.Seq < 0 {
		return 0, true, errors.New("state.json 没有有效的 highest_seq")
	}
	return *disk.Seq, true, nil
}

func unknownReport(id string, t tombstone) protocol.InstanceReport {
	r := t.report(id) // 仅上报已知的墓碑水位，不猜测目录对应的水位。
	r.State, r.LastError = protocol.StateFailed, unknownSequence
	return r
}

// quarantineLocked 将未知目录原子移出活动路径。新旧路径在同一个父目录；新建用独立的临时目录，
// 中断留下的半成品不会在下次接管时挤掉这份隔离目录。调用方持有 mu。
func (s *Supervisor) quarantineLocked(id string) error {
	from, to := filepath.Join(s.root(), id), filepath.Join(s.root(), quarantinePrefix+id)
	if _, err := os.Lstat(from); err == nil {
		// 旧移除的授权不能用于接管时产生的新副本。先持久化取消授权，即使改名后崩溃也安全。
		if prior := s.graves[id]; prior.CleanQuarantine {
			prior.CleanQuarantine = false
			if err := s.setGraveLocked(id, prior); err != nil {
				return err
			}
		}
		if err := os.RemoveAll(to); err != nil {
			return err
		}
		if err := os.Rename(from, to); err != nil {
			return err
		}
		s.Log.Warn("已隔离序号未知的实例目录", "instance", id, "path", to)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// 上一次可能已改名但未能同步；不要删除已经隔离的目录。
	if err := syncDir(s.root()); err != nil {
		return err
	}
	s.fault("quarantined")
	delete(s.unknown, id)
	return nil
}

// setGrave 写入墓碑，确认落盘后才更新内存。返回错误时墓碑没有写入，或者还不能确定（见 confirm）。
func (s *Supervisor) setGrave(id string, t tombstone) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.setGraveLocked(id, t)
}

func (s *Supervisor) setGraveLocked(id string, t tombstone) error {
	if err := s.confirmLocked(); err != nil {
		return err
	}
	next := maps.Clone(s.graves)
	next[id] = t
	err := s.fault("bury")
	if err == nil {
		err = writeJSON(s.gravesPath(), next)
	}
	if err == nil {
		err = s.fault("bury-sync")
	}
	if err == nil {
		s.graves = next
		return nil
	}
	s.doubt[id] = true
	if s.confirmLocked() == nil && s.graves[id] == t {
		return nil
	}
	return err
}

// confirm 在该实例的墓碑写入结果不确定时，以磁盘上的内容为准重新确认。
// 失败时不得对该实例执行任何命令：墓碑若其实已写入，重启后会据此删除实例。
func (s *Supervisor) confirm(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.doubt[id] {
		return nil
	}
	return s.confirmLocked()
}

func (s *Supervisor) confirmLocked() error {
	if len(s.doubt) == 0 {
		return nil
	}
	if err := s.fault("bury-sync"); err != nil {
		return err
	}
	graves, err := s.readGraves()
	if err != nil {
		return err
	}
	if err := syncDir(s.Dir); err != nil {
		return err
	}
	s.graves = graves
	clear(s.doubt)
	return nil
}

func (s *Supervisor) grave(id string) tombstone {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.graves[id]
}

// discardInstanceDir 先整体改名再清理，避免把半删的目录留在活动路径。
func (s *Supervisor) discardInstanceDir(id string) error {
	dir, trash := filepath.Join(s.root(), id), filepath.Join(s.root(), trashPrefix+id)
	if err := os.RemoveAll(trash); err != nil {
		return err
	}
	if err := os.Rename(dir, trash); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := syncDir(s.root()); err != nil {
		return err
	}
	return os.RemoveAll(trash)
}

// purge 删除实例目录，再把墓碑改为 done。可以重复执行，失败时墓碑保持 removing。
// 调用时进程必须已经停止，且同一实例没有其他操作在进行。
func (s *Supervisor) purge(id string) error {
	if err := s.fault("purge"); err != nil {
		return err
	}
	if err := s.discardInstanceDir(id); err != nil {
		return err
	}
	t := s.grave(id)
	if t.CleanQuarantine {
		if err := s.discardInstanceDir(quarantinePrefix + id); err != nil {
			return fmt.Errorf("清理隔离目录: %w", err)
		}
	}
	t.Stage, t.CleanQuarantine = stageDone, false
	return s.setGrave(id, t)
}

// remove 依次写入墓碑、停止进程、删除目录。墓碑一旦写入，实例就不会再被启动；
// 之后任何一步失败，都由同一命令、更新的命令或下次启动继续。
func (s *Supervisor) remove(id, cmdID string, seq int64) (any, *protocol.Error) {
	var i *instance
	for {
		s.mu.Lock()
		i = s.instances[id]
		s.mu.Unlock()
		if i == nil {
			break
		}
		i.op.Lock()
		if !i.removed {
			defer i.op.Unlock()
			break
		}
		i.op.Unlock()
	}

	unsure := s.confirm(id)
	t := s.grave(id)
	highest := t.Seq
	report := func() protocol.InstanceReport { return t.report(id) }
	if i != nil {
		highest = max(highest, i.st.HighestSeq)
		report = i.snapshot
	}
	if unsure != nil {
		return report(), internal("无法确认墓碑是否已写入", unsure)
	}
	if i == nil {
		s.mu.Lock()
		if s.unknown[id] {
			r := unknownReport(id, t)
			if seq <= t.Seq {
				s.mu.Unlock()
				return r, stale("命令序号", seq, t.Seq)
			}
			if err := s.quarantineLocked(id); err != nil {
				s.mu.Unlock()
				return r, internal("隔离实例目录", err)
			}
		}
		s.mu.Unlock()
	}
	// 墓碑中的命令再次到达：实例若在那之后重新建立过，这条命令已经过期，不能再删除。
	resumed := t.CommandID == cmdID && t.Seq == seq && seq == highest
	if !resumed {
		if seq <= highest {
			return report(), stale("命令序号", seq, highest)
		}
		next := tombstone{Stage: stageRemoving, Kind: t.Kind, Seq: seq, Revision: t.Revision, CommandID: cmdID, CleanQuarantine: true}
		if i != nil {
			next.Revision = max(next.Revision, i.st.HighestRevision)
			if i.st.Kind != "" {
				next.Kind = i.st.Kind
			}
		}
		if err := s.setGrave(id, next); err != nil {
			return report(), internal("写入墓碑", err)
		}
		t = next
		s.fault("buried")
	}
	var err error
	if i != nil {
		i.leaving, i.st.HighestSeq = true, seq
		err = i.leave()
	} else if t.Stage != stageDone {
		err = s.purge(id)
	}
	if err != nil {
		return report(), internal("移除没有完成", err)
	}
	return t.report(id), nil
}

func (s *Supervisor) root() string { return filepath.Join(s.Dir, "instances") }

// SupportsUpgrade 只有能够安全启动并收回本地子进程的平台才声明升级能力。
func (s *Supervisor) SupportsUpgrade() bool {
	_, err := sysProcAttr()
	return err == nil && s.versions != nil && s.upgradeSlot != nil
}

// Started 在 Run 完成初始看护登记后关闭；此后可以执行面板命令。
func (s *Supervisor) Started() <-chan struct{} { return s.started }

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
	close(s.started)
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
				return i.apply(ctx, commandID, p, progress, false)
			})
		})
	case protocol.TypeInstanceUpgrade:
		result, e = decode(payload, func(p protocol.InstanceUpgrade) (any, *protocol.Error) {
			if p.JobID == "" {
				return nil, invalid("缺少升级任务 ID")
			}
			if err := checkApply(p.Apply); err != nil {
				return nil, err
			}
			select {
			case s.upgradeSlot <- struct{}{}:
				defer func() { <-s.upgradeSlot }()
			case <-ctx.Done():
				return nil, internal("等待升级中断", ctx.Err())
			}
			r, e := s.withInstance(p.Apply.InstanceID, p.Apply.Seq, nil, func(i *instance) (any, *protocol.Error) {
				return i.apply(ctx, commandID, p.Apply, progress, true)
			})
			if rep, ok := r.(protocol.InstanceReport); ok {
				r = protocol.ApplyResult{Report: rep, Method: "none"}
			}
			return r, e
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
			return s.remove(p.InstanceID, commandID, p.Seq)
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
	reply := func(r protocol.InstanceReport, e *protocol.Error) (any, *protocol.Error) {
		if create != nil {
			return protocol.ApplyResult{Report: r, Method: "none"}, e
		}
		return r, e
	}
	for {
		s.mu.Lock()
		i := s.instances[id]
		if i == nil {
			if s.doubt[id] {
				if err := s.confirmLocked(); err != nil {
					t := s.graves[id]
					s.mu.Unlock()
					return reply(t.report(id), internal("无法确认墓碑是否已写入", err))
				}
			}
			t := s.graves[id]
			r := t.report(id)
			unknown := s.unknown[id]
			if unknown {
				r = unknownReport(id, t)
			}
			var e *protocol.Error
			switch {
			case seq <= t.Seq:
				e = stale("命令序号", seq, t.Seq)
			case create == nil && unknown:
				e = &protocol.Error{Code: protocol.ErrInternal, Message: unknownSequence}
			case create == nil && t.Stage != stageRemoving:
				e = &protocol.Error{Code: protocol.ErrInstanceNotFound, Message: "实例不存在"}
			case create != nil && create.Revision <= t.Revision:
				e = stale("修订号", create.Revision, t.Revision)
			}
			if e != nil {
				s.mu.Unlock()
				return reply(r, e)
			}
			if unknown {
				if err := s.quarantineLocked(id); err != nil {
					s.mu.Unlock()
					return reply(r, internal("隔离实例目录", err))
				}
			}
			if t.Stage == stageRemoving { // 先补完移除；未知目录已移出活动路径
				s.mu.Unlock()
				if err := s.purge(id); err != nil {
					return reply(r, internal("实例的上一次移除没有完成", err))
				}
				continue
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
		if err := s.confirm(id); err != nil {
			i.op.Unlock()
			return reply(i.snapshot(), internal("无法确认墓碑是否已写入", err))
		}
		if t := s.grave(id); !i.leaving && t.Stage == stageRemoving && t.Seq > i.st.HighestSeq {
			i.leaving, i.st.HighestSeq = true, t.Seq // 上次写入墓碑时报错，但其实已写入：继续移除
		}
		if i.leaving {
			var e *protocol.Error
			if seq <= i.st.HighestSeq {
				e = stale("命令序号", seq, i.st.HighestSeq)
			} else if err := i.leave(); err != nil {
				e = internal("实例的上一次移除没有完成", err)
			}
			i.op.Unlock()
			if e != nil {
				return reply(i.snapshot(), e)
			}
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
	out := make([]protocol.InstanceReport, 0, len(list)+len(s.unknown))
	for id := range s.unknown {
		out = append(out, unknownReport(id, s.graves[id]))
	}
	s.mu.Unlock()
	for _, i := range list {
		out = append(out, i.snapshot())
	}
	slices.SortFunc(out, func(a, b protocol.InstanceReport) int { return strings.Compare(a.InstanceID, b.InstanceID) })
	return out
}

// InstanceRemoved reports a completed removal, not a stop, a detach, or
// absence due to a quarantined instance. Re-created instances are live again.
func (s *Supervisor) InstanceRemoved(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.graves[id].Stage == stageDone && s.instances[id] == nil && !s.unknown[id] && !s.doubt[id]
}

// Admin 是运行中的 frp 进程的本地管理接口，供流量采集使用。
type Admin struct {
	URL      string // http://127.0.0.1:端口
	User     string
	Password string
	Epoch    string
	Location *time.Location // identical for repeated reads of one frps process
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
	return Admin{URL: "http://" + i.admin.addr(), User: i.admin.User, Password: i.admin.Password, Epoch: i.report.Epoch, Location: i.location}, true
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
