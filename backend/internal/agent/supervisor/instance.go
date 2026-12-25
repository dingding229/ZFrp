package supervisor

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

const (
	trashPrefix = ".trash-"
	maxBackoff  = 60 * time.Second
	stableReset = 60 * time.Second // 稳定运行这么久后重新计算重启间隔
)

// instance 是一个 frps 或 frpc 实例。
type instance struct {
	id  string
	s   *Supervisor
	dir string

	// op 保证命令与看护动作串行。以下字段只在持有 op 时访问。
	op      sync.Mutex
	st      state
	cur     *source // 当前配置，nil 表示没有
	proc    *process
	removed bool
	crashes int       // 连续异常退出次数
	retryAt time.Time // 下次允许自动启动的时间
	notes   []protocol.Event
	wake    chan struct{}

	// mu 只保护快照，绝不在持有时做耗时操作。
	mu     sync.Mutex
	report protocol.InstanceReport
	admin  endpoint
}

func (s *Supervisor) newInstance(id string) *instance {
	return &instance{id: id, s: s, dir: filepath.Join(s.root(), id), wake: make(chan struct{}, 1)}
}

func (i *instance) path(parts ...string) string {
	return filepath.Join(append([]string{i.dir}, parts...)...)
}
func (i *instance) logPath() string { return i.path("logs", "frp.log") }

func (i *instance) save() error { return writeJSON(i.path("state.json"), i.st) }

// create 建立全新的目录，清除同名的残留。曾被移除的实例沿用墓碑中的最大序号与修订号。
func (i *instance) create(t tombstone) error {
	if err := os.RemoveAll(i.dir); err != nil {
		return err
	}
	if err := os.MkdirAll(i.path("logs"), 0o700); err != nil {
		return err
	}
	i.st = state{DesiredState: protocol.DesiredStopped, HighestSeq: t.Seq, HighestRevision: t.Revision}
	if err := i.save(); err != nil {
		return err
	}
	i.update(protocol.StateStopped, "")
	return syncDir(i.s.root())
}

// load 读取本地状态，并完成中断的切换。
func (i *instance) load() error {
	if err := readJSON(i.path("state.json"), &i.st); err != nil {
		return err
	}
	for _, d := range []string{"candidate", trashPrefix + "current"} {
		if err := os.RemoveAll(i.path(d)); err != nil {
			return err
		}
	}
	if sw := i.st.Switching; sw != nil {
		if err := i.restoreFiles(*sw); err != nil {
			return fmt.Errorf("恢复中断的切换: %w", err)
		}
		i.st.Last = &lastResult{CommandID: sw.CommandID, Error: &protocol.Error{
			Code: protocol.ErrInterrupted, Message: "agent 在切换配置时重启，已恢复到切换前的状态"}}
		i.st.Switching = nil
		if err := i.save(); err != nil {
			return err
		}
		i.note(protocol.LevelWarning, "config.interrupted",
			fmt.Sprintf("切换到修订 %d 时 agent 重启，已恢复到切换前的状态", sw.Revision))
	}
	if i.st.Revision > 0 {
		var src source
		if err := readJSON(i.path("current", "source.json"), &src); err != nil {
			return fmt.Errorf("读取当前配置: %w", err)
		}
		i.cur = &src
	}
	i.update(protocol.StateStopped, "")
	return nil
}

// restoreFiles 把目录恢复到切换前。每一步都可重复执行，恢复过程中再次中断也不会丢失配置。
func (i *instance) restoreFiles(sw switching) error {
	hasPrevious, err := exists(i.path("previous"))
	if err != nil {
		return err
	}
	hasCurrent, err := exists(i.path("current"))
	if err != nil {
		return err
	}
	if hasCurrent {
		var src source
		if readJSON(i.path("current", "source.json"), &src) == nil && src.Revision != sw.Revision {
			return nil // 尚未换入新配置，或已经恢复
		}
		if sw.HadPrevious && !hasPrevious {
			return errors.New("备份配置缺失")
		}
		if err := i.trash("current"); err != nil {
			return err
		}
	}
	if sw.HadPrevious {
		if err := os.Rename(i.path("previous"), i.path("current")); err != nil {
			return err
		}
	}
	return syncDir(i.dir)
}

// trash 先改名再删除，避免留下只剩一半的目录。
func (i *instance) trash(name string) error {
	dst := i.path(trashPrefix + name)
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	if err := os.Rename(i.path(name), dst); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return os.RemoveAll(dst)
}

// ---------- 状态与事件 ----------

// publish 更新快照，有变化时通知。
func (i *instance) publish(s protocol.State, lastError string) {
	if i.update(s, lastError) {
		i.s.Changed()
	}
}

// update 更新快照并返回是否有变化。调用方持有 op，或实例尚未公开。
func (i *instance) update(s protocol.State, lastError string) bool {
	r := protocol.InstanceReport{
		InstanceID: i.id, Kind: i.st.Kind, State: s, DesiredState: i.st.DesiredState,
		FRPVersion: i.st.Version, AppliedRevision: i.st.Revision, AppliedDigest: i.st.Digest,
		HighestRevision: i.st.HighestRevision, HighestSeq: i.st.HighestSeq, LastError: lastError,
	}
	var admin endpoint
	if i.proc != nil {
		started := i.proc.started
		r.Epoch, r.StartedAt, r.FRPVersion, admin = i.proc.epoch, &started, i.proc.version, i.proc.admin
	}
	i.mu.Lock()
	if s == protocol.StateRunning && i.report.Epoch == r.Epoch {
		r.Proxies = i.report.Proxies
	}
	changed := !reflect.DeepEqual(r, i.report)
	i.report, i.admin = r, admin
	i.mu.Unlock()
	return changed
}

func (i *instance) setProxies(p []protocol.ProxyStatus) {
	i.mu.Lock()
	changed := !reflect.DeepEqual(p, i.report.Proxies)
	i.report.Proxies = p
	i.mu.Unlock()
	if changed {
		i.s.Changed()
	}
}

func (i *instance) snapshot() protocol.InstanceReport {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.report
}

// note 记录事件，由 flush 发出。启动恢复阶段还不能发送，因此先缓存。
func (i *instance) note(level protocol.EventLevel, typ, msg string) {
	i.notes = append(i.notes, protocol.Event{InstanceID: i.id, Level: level, Type: typ, Message: msg, OccurredAt: time.Now().UTC()})
}

func (i *instance) flush() {
	for _, e := range i.notes {
		i.s.Emit(e)
	}
	i.notes = nil
}

// ---------- 看护 ----------

func (i *instance) loop(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			i.op.Lock()
			defer i.op.Unlock()
			i.stopProcess()
			if !i.removed {
				i.publish(protocol.StateStopped, "")
			}
			return
		case <-i.wake:
		case <-timer.C:
		}
		i.op.Lock()
		if i.removed {
			i.op.Unlock()
			return
		}
		next := i.tick(ctx)
		i.op.Unlock()
		timer.Reset(next)
	}
}

func (i *instance) poke() {
	select {
	case i.wake <- struct{}{}:
	default:
	}
}

// tick 处理异常退出、按退避重启，并刷新运行状态。返回下次检查的间隔。
func (i *instance) tick(ctx context.Context) time.Duration {
	defer i.flush()
	if i.proc != nil && i.proc.exited() {
		i.crashed()
	}
	if i.proc == nil {
		if i.st.DesiredState != protocol.DesiredRunning || i.cur == nil || ctx.Err() != nil {
			return time.Hour // 由命令唤醒
		}
		if wait := time.Until(i.retryAt); wait > 0 {
			return wait
		}
		if err := i.startProcess(); err != nil {
			i.failed(err.Error())
			return time.Until(i.retryAt)
		}
	}
	if !i.proc.admin.healthy(ctx) {
		// 启动中，或进程无响应。后者只报告，不擅自结束可能仍在转发流量的进程。
		if time.Since(i.proc.started) > i.s.time.ready {
			i.publish(protocol.StateFailed, "frp 本地接口没有响应")
			return i.s.time.poll
		}
		i.publish(protocol.StateStarting, i.snapshot().LastError)
		return min(200*time.Millisecond, i.s.time.poll)
	}
	i.running(ctx)
	return i.s.time.poll
}

// running 在本地接口可用时刷新状态。
func (i *instance) running(ctx context.Context) {
	if i.crashes > 0 && time.Since(i.proc.started) > i.stableAfter() {
		i.note(protocol.LevelInfo, "instance.recovered", "frp 已恢复运行")
		i.crashes = 0
	}
	i.publish(protocol.StateRunning, "")
	if i.st.Kind == protocol.KindFRPC {
		if p, err := i.proc.admin.proxies(ctx); err == nil {
			i.setProxies(p)
		}
	}
}

func (i *instance) stableAfter() time.Duration {
	// 间隔已经拉长时，要求更长的稳定时间，避免反复崩溃的进程被当作已恢复。
	return min(stableReset, i.s.time.stable*time.Duration(1<<min(i.crashes, 5)))
}

// crashed 处理未经请求的退出。
func (i *instance) crashed() {
	msg := "frp 异常退出：" + i.exitReason()
	i.proc = nil
	i.failed(msg)
}

func (i *instance) failed(msg string) {
	i.retryAt = time.Now().Add(min(i.s.time.backoff<<min(i.crashes, 6), maxBackoff))
	if i.crashes++; i.crashes == 1 { // 反复失败时只上报一次，恢复后重新计
		i.note(protocol.LevelError, "instance.crashed", msg)
	}
	i.s.Log.Warn("frp 未在运行", "instance", i.id, "reason", msg, "attempt", i.crashes)
	i.publish(protocol.StateFailed, msg)
}

func (i *instance) exitReason() string {
	msg := i.proc.exit
	if out := i.cur.clean(i.proc.out.String()); out != "" {
		msg += "：" + out
	}
	return msg
}

// ---------- 进程 ----------

// startProcess 用 current 中的配置启动进程，每次使用新的本地端口与口令。
func (i *instance) startProcess() error {
	port, err := freePort(i.cur.usedPorts())
	if err != nil {
		return err
	}
	admin := endpoint{Port: port, User: "zfrp", Password: rand.Text()}
	if err := i.writeConfig("current", *i.cur, admin); err != nil {
		return err
	}
	p, err := startProcess(i.s.versions.Path(i.cur.Version, i.cur.Kind), i.path("current", "config.json"), i.dir, i.poke)
	if err != nil {
		return err
	}
	p.admin, p.version = admin, i.cur.Version
	i.proc = p
	i.publish(protocol.StateStarting, "")
	i.s.Log.Info("frp 已启动", "instance", i.id, "kind", i.cur.Kind, "version", p.version, "pid", p.pid)
	return nil
}

func (i *instance) stopProcess() {
	if i.proc == nil {
		return
	}
	i.proc.stop()
	i.proc = nil
}

// writeConfig 写入 frp 实际加载的配置。token 路径始终指向 current，切换后无需改写。
func (i *instance) writeConfig(dir string, src source, admin endpoint) error {
	raw, err := src.render(admin, i.path("current", "token"), i.logPath())
	if err != nil {
		return err
	}
	return writeFile(i.path(dir, "config.json"), raw)
}

// check 确认进程稳定运行且本地接口可用；needLogin 时还要求 frpc 登录成功。
func (i *instance) check(ctx context.Context, needLogin bool) error {
	started := time.Now()
	ready := false
	for {
		if i.proc.exited() {
			return errors.New("frp 启动后退出：" + i.exitReason())
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		elapsed := time.Since(started)
		if !ready {
			ready = i.proc.admin.healthy(ctx)
		}
		switch {
		case !ready:
			if elapsed > i.s.time.ready {
				return errors.New("frp 本地接口在期限内没有响应")
			}
		case needLogin && !i.proc.admin.loggedIn(ctx):
			if elapsed > i.s.time.login {
				return errors.New("frpc 在期限内未能登录 frps，请检查地址、端口、协议与 token")
			}
		case time.Since(i.proc.started) >= i.s.time.stable:
			i.running(ctx)
			return nil
		}
		select {
		case <-time.After(100 * time.Millisecond):
		case <-i.proc.done:
		case <-ctx.Done():
		}
	}
}

// startChecked 停止旧进程、启动新进程并检查。随机选取的本地端口恰好被抢占时换端口重试。
func (i *instance) startChecked(ctx context.Context, needLogin bool) error {
	for attempt := 0; ; attempt++ {
		i.stopProcess()
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := i.startProcess(); err != nil {
			return err
		}
		err := i.check(ctx, needLogin)
		if err == nil || attempt == 2 || !i.proc.exited() ||
			!strings.Contains(i.proc.out.String(), "127.0.0.1:"+strconv.Itoa(i.proc.admin.Port)) {
			return err
		}
	}
}

// ---------- 命令 ----------

// begin 检查命令顺序，并在执行前把序号与命令 ID 写盘。change 与它们在同一次写入中生效。
// resumed 为真表示上次已开始执行该命令，但没有留下结果。
func (i *instance) begin(cmdID string, seq int64, change func()) (resumed bool, e *protocol.Error) {
	switch {
	case seq == i.st.HighestSeq && cmdID == i.st.CommandID:
		resumed = true
	case seq <= i.st.HighestSeq:
		return false, stale("命令序号", seq, i.st.HighestSeq)
	}
	old := i.st
	i.st.HighestSeq, i.st.CommandID = seq, cmdID
	change()
	if err := i.save(); err != nil {
		i.st = old
		return false, internal("保存状态", err)
	}
	i.republish()
	i.s.fault("begun")
	return resumed, nil
}

func stale(what string, got, highest int64) *protocol.Error {
	return &protocol.Error{Code: protocol.ErrStaleRevision, Message: fmt.Sprintf("%s %d 不大于已见过的 %d", what, got, highest)}
}

func (i *instance) apply(ctx context.Context, cmdID string, a protocol.InstanceApply, progress func(string)) (any, *protocol.Error) {
	defer i.flush()
	if last := i.st.Last; last != nil && last.CommandID == cmdID {
		return i.result(last.Method), last.Error
	}
	if i.st.Kind != "" && i.st.Kind != a.Kind {
		return i.result("none"), invalid("实例类型与本机记录不一致")
	}
	highest := i.st.HighestRevision
	resumed, e := i.begin(cmdID, a.Seq, func() {
		i.st.Kind, i.st.HighestRevision = a.Kind, max(highest, a.Revision)
	})
	if e != nil {
		return i.result("none"), e
	}
	if a.Revision == i.st.Revision && a.Digest == i.st.Digest {
		return i.unchanged(ctx, cmdID, a)
	}
	if a.Revision <= highest && !resumed {
		return i.finish(ctx, cmdID, a, "none", stale("修订号", a.Revision, highest))
	}

	if i.cur != nil && a.Digest == i.st.Digest { // 内容相同，只更新修订号
		i.st.Revision = a.Revision
		return i.unchanged(ctx, cmdID, a)
	}

	next := source{Kind: a.Kind, Revision: a.Revision, Digest: a.Digest, Version: a.Asset.Version, Config: a.Config, AuthToken: a.AuthToken}
	if e := i.s.versions.Ensure(ctx, a.Asset, func() { progress("downloading") }); e != nil {
		return i.finish(ctx, cmdID, a, "none", e)
	}
	progress("verifying")
	if e := i.prepare(ctx, next); e != nil {
		return i.finish(ctx, cmdID, a, "none", e)
	}
	method, e := i.swap(ctx, cmdID, a.DesiredState, next, progress)
	return i.finish(ctx, cmdID, a, method, e)
}

// unchanged 处理配置已经生效的下发。进程此时启动失败与配置无关，
// 由看护继续重试并体现在状态中，下发本身算成功。
func (i *instance) unchanged(ctx context.Context, cmdID string, a protocol.InstanceApply) (any, *protocol.Error) {
	e := i.settle(ctx, a.DesiredState)
	if e != nil && ctx.Err() == nil {
		i.s.Log.Warn("配置未变，但 frp 未能运行", "instance", i.id, "reason", e.Message)
		e = nil
	}
	return i.finish(ctx, cmdID, a, "none", e)
}

// finish 保存结果并生成回复。agent 退出导致的失败不保存：
// 切换前中断的命令由面板重发，切换中的由 load 恢复。
func (i *instance) finish(ctx context.Context, cmdID string, a protocol.InstanceApply, method string, e *protocol.Error) (any, *protocol.Error) {
	if e != nil && ctx.Err() != nil {
		return i.result(method), e
	}
	i.st.Switching = nil
	i.st.Last = &lastResult{CommandID: cmdID, Method: method, Error: e}
	if err := i.save(); err != nil {
		return i.result(method), internal("保存状态", err)
	}
	i.republish()
	if e != nil && e.Code != protocol.ErrStaleRevision { // 过期的命令由面板自动重新下发
		i.note(protocol.LevelError, "config."+string(e.Code), fmt.Sprintf("修订 %d 未生效：%s", a.Revision, e.Message))
	}
	i.s.fault("done")
	return i.result(method), e
}

func (i *instance) result(method string) protocol.ApplyResult {
	return protocol.ApplyResult{Report: i.snapshot(), Method: method}
}

// republish 在 st 变化后刷新快照，不改变进程状态。
func (i *instance) republish() {
	r := i.snapshot()
	i.publish(r.State, r.LastError)
	i.poke()
}

// prepare 写入候选配置并用目标版本的官方程序校验，不影响运行中的进程。
func (i *instance) prepare(ctx context.Context, next source) *protocol.Error {
	if _, err := parseConfig(next.Config); err != nil {
		return &protocol.Error{Code: protocol.ErrConfigInvalid, Message: "配置不是有效的 JSON 对象"}
	}
	err := os.RemoveAll(i.path("candidate"))
	if err == nil {
		err = os.Mkdir(i.path("candidate"), 0o700)
	}
	if err == nil {
		err = errors.Join(
			writeJSON(i.path("candidate", "source.json"), next),
			writeFile(i.path("candidate", "token"), []byte(next.AuthToken)),
			i.writeConfig("candidate", next, endpoint{Port: 1, User: "zfrp", Password: "verify"}))
	}
	if err != nil {
		return internal("写入候选配置", err)
	}
	ctx, cancel := context.WithTimeout(ctx, i.s.time.verify)
	defer cancel()
	// 不带 -c 时 verify 只提示并返回 0，必须始终传入。
	cmd := exec.CommandContext(ctx, i.s.versions.Path(next.Version, next.Kind), "verify", "-c", i.path("candidate", "config.json"))
	cmd.Dir, cmd.Env, cmd.WaitDelay = i.dir, childEnv(), 2*time.Second
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	msg := next.clean(string(out))
	if _, ok := errors.AsType[*exec.ExitError](err); !ok || ctx.Err() != nil {
		return internal("执行 verify", errors.New(next.clean(err.Error()+" "+msg)))
	}
	return &protocol.Error{Code: protocol.ErrConfigInvalid, Message: "frp 校验未通过：" + msg}
}

// swap 换入候选配置并使其生效，失败则恢复。
func (i *instance) swap(ctx context.Context, cmdID string, desired protocol.DesiredState, next source, progress func(string)) (string, *protocol.Error) {
	progress("switching")
	old, oldState, oldRunning := i.cur, i.st.DesiredState, i.proc != nil && !i.proc.exited()

	method := "restart"
	needLogin := false
	switch {
	case desired == protocol.DesiredStopped:
		method = "none"
	case old == nil || old.Version != next.Version:
		method = "install"
	case oldRunning && next.Kind == protocol.KindFRPC && sameCommon(*old, next):
		method = "reload"
	}
	if old != nil && oldRunning && next.Kind == protocol.KindFRPC && !sameLink(*old, next) {
		// 旧连接本来就没有登录成功时，恢复它没有意义，因此不以登录作为条件。
		needLogin = i.proc.admin.loggedIn(ctx)
	}

	i.st.Switching = &switching{CommandID: cmdID, Revision: next.Revision, HadPrevious: old != nil}
	if err := i.save(); err != nil {
		i.st.Switching = nil
		return method, internal("保存状态", err)
	}
	i.s.fault("marked")

	err := i.promote(old != nil)
	if err == nil {
		i.cur, i.st.DesiredState = &next, desired
		i.s.fault("promoted")
		err = i.activate(ctx, method, needLogin, progress)
	}
	if err == nil {
		i.s.fault("activated")
		i.st.Revision, i.st.Digest, i.st.Version = next.Revision, next.Digest, next.Version
		i.crashes = 0
		return method, nil
	}
	if ctx.Err() != nil {
		return method, internal("切换中断", ctx.Err()) // 保留切换标记，下次启动时恢复
	}
	return method, i.rollback(ctx, method, old, oldState, next, err)
}

// promote 将 current 改名为 previous，candidate 改名为 current。
func (i *instance) promote(hadCurrent bool) error {
	if err := i.trash("previous"); err != nil {
		return err
	}
	if hadCurrent {
		if err := os.Rename(i.path("current"), i.path("previous")); err != nil {
			return err
		}
		i.s.fault("renamed")
	}
	if err := os.Rename(i.path("candidate"), i.path("current")); err != nil {
		return err
	}
	return syncDir(i.dir)
}

func (i *instance) activate(ctx context.Context, method string, needLogin bool, progress func(string)) error {
	if i.st.DesiredState == protocol.DesiredStopped {
		i.stopProcess()
		i.publish(protocol.StateStopped, "")
		return nil
	}
	progress("checking")
	if method == "reload" {
		return i.reload(ctx)
	}
	return i.startChecked(ctx, needLogin)
}

// reload 沿用运行中进程的本地端口与口令写入新配置，再通知 frpc 重新加载。
func (i *instance) reload(ctx context.Context) error {
	if err := i.writeConfig("current", *i.cur, i.proc.admin); err != nil {
		return err
	}
	if err := i.proc.admin.reload(ctx); err != nil {
		return err
	}
	return i.check(ctx, false)
}

// rollback 恢复旧文件并使其重新生效。
func (i *instance) rollback(ctx context.Context, method string, old *source, oldState protocol.DesiredState, next source, cause error) *protocol.Error {
	reason := next.clean(cause.Error())
	i.s.Log.Warn("新配置未能生效，正在恢复", "instance", i.id, "revision", next.Revision, "reason", reason)
	i.s.fault("rollback")
	if old == nil {
		i.stopProcess()
	}
	if err := i.restoreFiles(*i.st.Switching); err != nil {
		return &protocol.Error{Code: protocol.ErrRollbackFailed, Message: reason + "；恢复旧配置失败：" + err.Error()}
	}
	i.cur, i.st.DesiredState = old, oldState
	i.s.fault("restored")

	if old == nil {
		i.st.DesiredState = protocol.DesiredStopped
		i.publish(protocol.StateFailed, reason)
		return &protocol.Error{Code: protocol.ErrRolledBack, Message: "首次启动失败，已停止：" + reason}
	}
	var err error
	switch {
	case oldState == protocol.DesiredStopped:
		i.stopProcess()
		i.publish(protocol.StateStopped, "")
	case method == "reload" && !i.proc.exited():
		if err = i.reload(ctx); err != nil {
			err = i.startChecked(ctx, false)
		}
	default:
		err = i.startChecked(ctx, false)
	}
	if err != nil {
		if i.proc != nil && i.proc.exited() {
			i.crashed() // 交给看护按退避继续重试
		}
		return &protocol.Error{Code: protocol.ErrRollbackFailed, Message: reason + "；旧配置也未能启动：" + old.clean(err.Error())}
	}
	return &protocol.Error{Code: protocol.ErrRolledBack, Message: "已恢复上一份配置。原因：" + reason}
}

// settle 让进程符合期望状态，不改变配置。
func (i *instance) settle(ctx context.Context, desired protocol.DesiredState) *protocol.Error {
	if i.st.DesiredState != desired {
		i.st.DesiredState = desired
		if err := i.save(); err != nil {
			return internal("保存状态", err)
		}
	}
	if desired == protocol.DesiredStopped {
		i.stopProcess()
		i.crashes = 0
		i.publish(protocol.StateStopped, "")
		return nil
	}
	if i.proc != nil && !i.proc.exited() && i.proc.admin.healthy(ctx) {
		i.running(ctx)
		return nil
	}
	i.crashes, i.retryAt = 0, time.Time{}
	if err := i.startChecked(ctx, false); err != nil {
		if ctx.Err() == nil && i.proc != nil && i.proc.exited() {
			i.crashed()
		}
		return internal("启动失败，将继续重试", errors.New(i.cur.clean(err.Error())))
	}
	return nil
}

func (i *instance) control(ctx context.Context, cmdID string, c protocol.InstanceControl) (any, *protocol.Error) {
	defer i.flush()
	desired := protocol.DesiredRunning
	switch c.Action {
	case protocol.ActionStop:
		desired = protocol.DesiredStopped
	case protocol.ActionStart, protocol.ActionRestart:
	default:
		return i.snapshot(), invalid("不支持的操作")
	}
	resumed, e := i.begin(cmdID, c.Seq, func() {
		if i.cur != nil {
			i.st.DesiredState = desired
		}
	})
	if e != nil {
		return i.snapshot(), e
	}
	if i.cur == nil {
		return i.snapshot(), &protocol.Error{Code: protocol.ErrInstanceNotFound, Message: "实例还没有可用的配置"}
	}
	if c.Action == protocol.ActionRestart {
		if resumed { // 上次执行到一半时 agent 重启，进程已随之重新拉起
			return i.snapshot(), nil
		}
		i.stopProcess()
	}
	e = i.settle(ctx, desired)
	i.poke()
	return i.snapshot(), e
}

// remove 先写墓碑，再停止进程、删除文件。墓碑已写而目录还在，说明中途中断，由 New 继续。
func (i *instance) remove(cmdID string, seq int64) (any, *protocol.Error) {
	t, e := i.s.bury(i.id, cmdID, seq, tombstone{Kind: i.st.Kind, Seq: i.st.HighestSeq, Revision: i.st.HighestRevision, CommandID: i.st.CommandID})
	if e != nil {
		return i.snapshot(), e
	}
	i.s.fault("buried")
	i.st.HighestSeq, i.st.CommandID, i.st.DesiredState = seq, cmdID, protocol.DesiredStopped
	i.stopProcess()
	// 先整体改名，中断后由 New 清理。
	dst := filepath.Join(i.s.root(), trashPrefix+i.id)
	err := os.RemoveAll(dst)
	if err == nil {
		err = os.Rename(i.dir, dst)
	}
	if err != nil {
		i.publish(protocol.StateFailed, "删除实例文件失败："+err.Error())
		return i.snapshot(), internal("删除实例", err)
	}
	i.removed = true
	i.s.mu.Lock()
	delete(i.s.instances, i.id)
	i.s.mu.Unlock()
	i.poke()
	if err := errors.Join(syncDir(i.s.root()), os.RemoveAll(dst)); err != nil {
		i.s.Log.Warn("删除实例文件未完成，下次启动时继续", "instance", i.id, "error", err)
	}
	return t.report(i.id), nil
}
