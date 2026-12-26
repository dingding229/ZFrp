package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

const (
	trashPrefix  = ".trash-"
	createPrefix = ".create-"
	maxBackoff   = 60 * time.Second
	stableReset  = 60 * time.Second // 稳定运行这么久后重新计算重启间隔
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
	pending *recovery // 非空表示切换还没有得出结果
	leaving bool      // 墓碑已写入，等待停止并删除
	removed bool
	crashes int       // 连续异常退出次数
	retryAt time.Time // 下次允许自动启动的时间
	notes   []protocol.Event
	wake    chan struct{}

	logSecrets atomic.Pointer[logSecretsState] // immutable snapshots for log readers

	// mu 只保护快照，绝不在持有时做耗时操作。
	mu       sync.Mutex
	report   protocol.InstanceReport
	admin    endpoint
	location *time.Location
}

func (s *Supervisor) newInstance(id string) *instance {
	return &instance{id: id, s: s, dir: filepath.Join(s.root(), id), wake: make(chan struct{}, 1)}
}

func (i *instance) path(parts ...string) string {
	return filepath.Join(append([]string{i.dir}, parts...)...)
}
func (i *instance) logPath() string { return i.path("logs", "frp.log") }

// recovery 是一次没有得出结果的切换。它存在时，文件未必与 st 一致：不得启动进程，也不得执行新的下发。
type recovery struct {
	restart bool       // 断电恢复升级时，旧进程确认可运行后才保存结果
	login   bool       // 升级前 frpc 已连接，回退必须重新登录
	last    lastResult // 恢复完成后记为该命令的结果
	files   bool       // 文件已恢复，只差写入状态
	mark    bool       // 磁盘上的切换标记可能已被清除，移动文件前须重新写入
	reach   reach
}

// reach 是切换对进程的影响到了哪一步，决定恢复时能否保留原进程。
type reach int

const (
	untouched      reach = iota // 没有通知也没有停止原进程，它仍在使用旧配置
	reloadAnswered              // frpc 已答复 reload，不会再有变化，可以再次 reload 换回旧配置
	reloadUnknown               // reload 没有答复，新配置可能稍后才被应用，只能结束该进程
	replaced                    // 已开始停止原进程
)

func (p *process) usable() bool { return p != nil && !p.exited() && !p.killed }

func interrupted(cmdID string) lastResult {
	return lastResult{CommandID: cmdID, Error: &protocol.Error{
		Code: protocol.ErrInterrupted, Message: "agent 在切换配置时重启，已恢复到切换前的状态"}}
}

// commit 一次写入新的状态，成功后才更新内存。
// 返回错误时，磁盘上可能是旧内容，也可能已是新内容（改名成功但目录同步失败）。
func (i *instance) commit(change func(*state)) error {
	next := i.st
	change(&next)
	err := i.s.fault("save")
	if err == nil {
		err = writeJSON(i.path("state.json"), next)
	}
	if err == nil {
		err = i.s.fault("saved")
	}
	if err == nil {
		i.st = next
	}
	return err
}

// create 建立全新的目录，清除同名的残留。先在临时目录写入完整状态，再整体发布。
// 曾被移除的实例沿用墓碑中的最大序号与修订号。
func (i *instance) create(t tombstone) error {
	stage := filepath.Join(i.s.root(), createPrefix+i.id)
	if err := os.RemoveAll(stage); err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := os.MkdirAll(filepath.Join(stage, "logs"), 0o700); err != nil {
		return err
	}
	i.st = state{DesiredState: protocol.DesiredStopped, HighestSeq: t.Seq, HighestRevision: t.Revision}
	if err := writeJSON(filepath.Join(stage, "state.json"), i.st); err != nil {
		return err
	}
	i.s.fault("create-staged")
	if err := os.RemoveAll(i.dir); err != nil {
		return err
	}
	if err := os.Rename(stage, i.dir); err != nil {
		return err
	}
	i.update(protocol.StateStopped, "")
	return syncDir(i.s.root())
}

// load 读取本地状态，并完成中断的切换。只有 state.json 无法使用时返回错误。
func (i *instance) load() error {
	if err := readJSON(i.path("state.json"), &i.st); err != nil {
		return err
	}
	_ = i.recordLogSecrets(source{}, endpoint{}) // 启动/下发前会再次确认持久标记。
	for _, d := range []string{"candidate", trashPrefix + "current", trashPrefix + "previous"} {
		if err := os.RemoveAll(i.path(d)); err != nil {
			i.s.Log.Warn("残留目录无法删除", "instance", i.id, "path", d, "error", err)
		}
	}
	if sw := i.st.Switching; sw != nil {
		i.pending = &recovery{last: interrupted(sw.CommandID), restart: sw.Upgrade, login: sw.Login}
		i.note(protocol.LevelWarning, "config.interrupted",
			fmt.Sprintf("切换到修订 %d 时 agent 重启，将恢复到切换前的状态", sw.Revision))
		recover := i.recover
		if sw.Upgrade {
			recover = i.restore
		}
		if err := recover(); err != nil {
			// 两份文件都还在，由看护继续重试，不能当作没有这个实例。
			i.update(protocol.StateFailed, unrecovered(err).Message)
			return nil
		}
	} else if err := i.loadCurrent(); err != nil {
		// 无法确定应运行哪份配置。按没有配置上报，面板会重新下发；序号仍然有效。
		i.s.Log.Error("本地配置与记录不一致", "instance", i.id, "error", err)
		i.note(protocol.LevelError, "config.damaged", "本地配置损坏，等待面板重新下发")
		i.st.Revision, i.st.Digest, i.st.Version = 0, "", ""
		i.update(protocol.StateFailed, "本地配置损坏，等待面板重新下发")
		return nil
	}
	i.update(protocol.StateStopped, "")
	return nil
}

// loadCurrent 读取 current，并确认它就是 state.json 记录的那一份。
// 修订号可以不同：内容不变的下发只推进 state.json 中的修订号。
func (i *instance) loadCurrent() error {
	i.cur = nil
	if i.st.Revision == 0 {
		return nil
	}
	var src source
	if err := readJSON(i.path("current", "source.json"), &src); err != nil {
		return fmt.Errorf("读取当前配置: %w", err)
	}
	if src.Digest != i.st.Digest || src.Version != i.st.Version || src.Kind != i.st.Kind ||
		src.Digest != protocol.ConfigDigest(src.Kind, src.Version, src.Config, src.AuthToken) {
		return errors.New("当前配置的内容与记录的摘要或版本不符")
	}
	i.cur = &src
	return nil
}

// restore 恢复切换前的文件并确认内容。失败时保留切换标记与两份文件，可以重试。
func (i *instance) restore() error {
	r := i.pending
	if r.files {
		return nil
	}
	if r.reach == reloadUnknown || (i.st.Switching.Upgrade && r.reach == replaced) {
		// 请求可能已读入新配置。在确认原进程退出前，保留切换标记及两份配置。
		if err := i.stopProcess(); err != nil {
			return err
		}
	}
	if r.mark {
		if err := i.commit(func(*state) {}); err != nil {
			return err
		}
		r.mark = false
	}
	if err := i.restoreFiles(*i.st.Switching); err != nil {
		return err
	}
	if err := i.loadCurrent(); err != nil {
		return err
	}
	r.files = true
	return nil
}

// recover 恢复文件，并在同一次写入中清除切换标记、记录结果。
func (i *instance) recover() error {
	if err := i.restore(); err != nil {
		return err
	}
	last := i.pending.last
	if err := i.commit(func(st *state) { st.Switching, st.Last = nil, &last }); err != nil {
		return err
	}
	i.pending = nil
	return nil
}

// resume 在看护和新命令之前补完没有做完的恢复。
func (i *instance) resume(ctx context.Context) error {
	if i.pending == nil {
		return nil
	}
	r := i.pending
	if r.restart {
		if err := i.restore(); err != nil {
			return err
		}
		if err := i.revive(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			i.failed(i.cur.clean(err.Error()))
			i.note(protocol.LevelError, "config.rollback_failed", "已恢复旧配置，但 frp 未能启动，将继续重试")
			r.last.Error = &protocol.Error{Code: protocol.ErrRollbackFailed, Message: "恢复旧配置后未能启动 frp，将继续重试"}
		}
		r.restart = false
		return i.recover()
	}
	hadFiles := r.files
	err := i.recover()
	if !hadFiles && r.files {
		if r.reach == untouched && i.proc.usable() {
			i.note(protocol.LevelInfo, "config.restored", "已恢复切换前的配置文件，frp 没有受影响")
			return err
		}
		// 文件恢复之前留下的进程可能仍在使用别的配置，由看护按恢复后的配置重新启动。
		if err := i.stopProcess(); err != nil {
			i.s.Log.Warn("恢复配置后无法停止旧进程", "instance", i.id, "error", err)
		}
		i.crashes, i.retryAt = 0, time.Time{}
		i.note(protocol.LevelInfo, "config.restored", "已恢复到切换前的配置")
		i.publish(protocol.StateStopped, "")
	}
	return err
}

func unrecovered(err error) *protocol.Error {
	return &protocol.Error{Code: protocol.ErrRollbackFailed, Message: "上次切换未能恢复，两份配置都已保留，将继续重试：" + err.Error()}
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
			return i.syncRestored() // 尚未换入新配置，或上次已经改回但没能同步
		}
		if sw.HadPrevious && !hasPrevious {
			return errors.New("备份配置缺失")
		}
		err := i.s.fault("restore-current")
		if err == nil {
			err = i.trash("current")
		}
		if err != nil {
			return err
		}
	}
	if sw.HadPrevious {
		if err := i.s.fault("restore-previous"); err != nil {
			return err
		}
		if err := os.Rename(i.path("previous"), i.path("current")); err != nil {
			return err
		}
	}
	return i.syncRestored()
}

func (i *instance) syncRestored() error {
	if err := i.s.fault("restore-sync"); err != nil {
		return err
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
	var loc *time.Location
	if i.proc != nil {
		started := i.proc.started
		r.Epoch, r.StartedAt, r.FRPVersion, admin = i.proc.epoch, &started, i.proc.version, i.proc.admin
		loc = i.proc.location
	}
	i.mu.Lock()
	if s == protocol.StateRunning && i.report.Epoch == r.Epoch {
		r.Proxies = i.report.Proxies
	}
	changed := !reflect.DeepEqual(r, i.report)
	i.report, i.admin, i.location = r, admin, loc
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
			if err := i.stopProcess(); err != nil {
				i.s.Log.Error("退出时无法停止 frp", "instance", i.id, "error", err)
			} else if !i.removed {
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
		if i.pending != nil {
			next = min(next, i.s.time.poll)
		}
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
	if i.leaving || ctx.Err() != nil {
		return time.Hour // 移除由命令继续
	}
	if err := i.resume(ctx); err != nil && (i.pending.restart || !i.pending.files) {
		i.publish(protocol.StateFailed, unrecovered(err).Message)
		return i.s.time.poll
	}
	if i.proc != nil && i.proc.exited() {
		if i.proc.killed {
			i.proc = nil
		} else {
			i.crashed()
		}
	}
	if i.proc != nil && i.proc.killed {
		i.s.signal(i.proc, syscall.SIGKILL)
		i.publish(protocol.StateFailed, "旧的 frp 进程在强制结束后仍未退出")
		return i.s.time.poll
	}
	if i.proc == nil {
		if i.st.DesiredState != protocol.DesiredRunning || i.cur == nil {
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
	if !i.alive(ctx) {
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

// alive 用于日常检查。首次须确认响应者就是本进程；此后端口一直由它占用，改用不写日志的端点。
func (i *instance) alive(ctx context.Context) bool {
	if i.proc.proven {
		return i.proc.admin.healthy(ctx)
	}
	i.proc.proven = i.s.ready(ctx, i.proc.admin, i.cur.Kind)
	return i.proc.proven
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
			clean := i.cur.cleaner(i.proc.admin.secrets()...)
			for n := range p {
				p[n].Error = clean(p[n].Error)
			}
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
	if out := i.cur.cleaner(i.proc.admin.secrets()...)(i.proc.out.String()); out != "" {
		msg += "：" + out
	}
	return msg
}

// ---------- 进程 ----------

// startProcess 使用每次启动分配的本地端口、实例持久口令和 current 中的配置。
func (i *instance) startProcess() error {
	port, err := i.s.pickPort(i.cur.usedPorts())
	if err != nil {
		return err
	}
	if err := i.recordLogSecrets(source{}, endpoint{}); err != nil {
		return err
	}
	password, err := i.loadAdminPassword()
	if err != nil {
		return err
	}
	admin := endpoint{Port: port, User: localAdminUser, Password: password}
	if err := i.writeConfig("current", "current", *i.cur, admin); err != nil {
		return err
	}
	var tz string
	var loc *time.Location
	if i.cur.Kind == protocol.KindFRPS {
		if tz, loc, err = i.s.frpsTimezone(i.dir); err != nil {
			return err
		}
	}
	p, err := startProcess(i.s.versions.Path(i.cur.Version, i.cur.Asset, i.cur.Kind), i.path("current", "config.json"), i.dir, tz, i.poke)
	if err != nil {
		return err
	}
	p.admin, p.version, p.location = admin, i.cur.Version, loc
	i.proc = p
	i.publish(protocol.StateStarting, "")
	i.s.Log.Info("frp 已启动", "instance", i.id, "kind", i.cur.Kind, "version", p.version, "pid", p.pid)
	return nil
}

// stopProcess 停止进程。返回错误时进程可能还在，proc 保留，不得启动替代进程。
func (i *instance) stopProcess() error {
	if i.proc == nil {
		return nil
	}
	if err := i.proc.stop(i.s.signal, i.s.time); err != nil {
		i.publish(protocol.StateFailed, err.Error())
		return err
	}
	i.proc = nil
	return nil
}

// leave 停止进程并删除文件。调用方已写入墓碑。
func (i *instance) leave() error {
	i.st.DesiredState = protocol.DesiredStopped
	if err := i.stopProcess(); err != nil {
		return err
	}
	if err := i.s.purge(i.id); err != nil {
		i.publish(protocol.StateFailed, "删除实例文件失败："+err.Error())
		return err
	}
	i.removed = true
	i.s.mu.Lock()
	delete(i.s.instances, i.id)
	i.s.mu.Unlock()
	i.poke()
	return nil
}

// writeConfig 写入 frp 实际加载的配置，token 从 tokenDir 中读取。
func (i *instance) writeConfig(dir, tokenDir string, src source, admin endpoint) error {
	raw, err := src.render(admin, i.path(tokenDir, "token"), i.logPath())
	if err != nil {
		return err
	}
	if dir == "candidate" {
		admin = endpoint{} // verify 使用占位口令，从不用于已启动的进程。
	}
	if err := i.recordLogSecrets(src, admin); err != nil {
		return err
	}
	return writeFile(i.path(dir, "config.json"), raw)
}

// check 确认进程稳定运行且本地接口可用；needLogin 时还要求 frpc 登录成功。
// 稳定期满后重新确认一次，不沿用之前的结论。全部步骤共用一个截止时间，反复波动也会在期限内得出结论。
func (i *instance) check(ctx context.Context, needLogin bool, stable time.Duration) error {
	limit := i.s.time.ready
	if needLogin {
		limit = i.s.time.login
	}
	life := ctx
	ctx, cancel := context.WithTimeout(life, limit)
	defer cancel()
	ready, reason := false, "frp 本地接口在期限内没有正确响应"
	for {
		if i.proc.exited() {
			return errors.New("frp 启动后退出：" + i.exitReason())
		}
		if err := life.Err(); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return errors.New(reason)
		}
		if !ready {
			if ready = i.s.ready(ctx, i.proc.admin, i.cur.Kind); ready {
				i.s.fault("ready")
			}
		}
		switch {
		case !ready:
		case needLogin && !i.proc.admin.loggedIn(ctx):
			reason = "frpc 在期限内未能登录 frps，请检查地址、端口、协议与 token"
		case time.Since(i.proc.started) >= stable:
			if ready = i.s.ready(ctx, i.proc.admin, i.cur.Kind); ready && !i.proc.exited() {
				i.proc.proven = true
				i.running(life)
				return nil
			}
			reason = "frp 本地接口在期限内没有持续正常响应"
		}
		select {
		case <-time.After(100 * time.Millisecond):
		case <-i.proc.done:
		case <-ctx.Done():
		}
	}
}

// startChecked 停止旧进程、启动新进程并检查。随机选取的本地端口恰好被抢占时换端口重试。
func (i *instance) startChecked(ctx context.Context, needLogin bool, stable time.Duration) error {
	for attempt := 0; ; attempt++ {
		if err := i.stopProcess(); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := i.startProcess(); err != nil {
			return err
		}
		err := i.check(ctx, needLogin, stable)
		if err == nil || attempt == 2 || !i.proc.exited() ||
			!strings.Contains(i.proc.out.String(), "127.0.0.1:"+strconv.Itoa(i.proc.admin.Port)) {
			return err
		}
	}
}

// ---------- 命令 ----------

// begin 检查命令顺序，并在执行前把序号与命令 ID 写盘。change 与它们在同一次写入中生效。
// resumed 为真表示上次已经通过全部检查并开始执行，但没有留下结果。
func (i *instance) begin(cmdID string, seq int64, change func(*state)) (resumed bool, e *protocol.Error) {
	if seq == i.st.HighestSeq && cmdID == i.st.CommandID {
		return true, nil
	}
	if seq <= i.st.HighestSeq {
		return false, stale("命令序号", seq, i.st.HighestSeq)
	}
	err := i.commit(func(st *state) {
		st.HighestSeq, st.CommandID = seq, cmdID
		change(st)
	})
	if err != nil {
		return false, internal("保存状态", err)
	}
	i.republish()
	i.s.fault("begun")
	return false, nil
}

func stale(what string, got, highest int64) *protocol.Error {
	return &protocol.Error{Code: protocol.ErrStaleRevision, Message: fmt.Sprintf("%s %d 不大于已见过的 %d", what, got, highest)}
}

func (i *instance) apply(ctx context.Context, cmdID string, a protocol.InstanceApply, progress func(string), upgrade bool) (any, *protocol.Error) {
	defer i.flush()
	if err := i.resume(ctx); err != nil {
		if last := i.pending.last; last.CommandID == cmdID {
			return i.result(last.Method), last.Error
		}
		return i.result("none"), unrecovered(err)
	}
	if last := i.st.Last; last != nil && last.CommandID == cmdID {
		return i.result(last.Method), last.Error
	}
	if i.st.Kind != "" && i.st.Kind != a.Kind {
		return i.result("none"), invalid("实例类型与本机记录不一致")
	}
	var old *protocol.Error
	if current := a.Revision == i.st.Revision && a.Digest == i.st.Digest; a.Revision <= i.st.HighestRevision && !current {
		old = stale("修订号", a.Revision, i.st.HighestRevision)
	}
	resumed, e := i.begin(cmdID, a.Seq, func(st *state) {
		st.Kind, st.HighestRevision = a.Kind, max(st.HighestRevision, a.Revision)
		if old != nil { // 与序号一起写盘，重启后重发也不会被当作已准入的命令继续执行
			st.Last = &lastResult{CommandID: cmdID, Method: "none", Error: old}
		}
	})
	if e == nil && !resumed {
		e = old
	}
	if e != nil {
		return i.result("none"), e
	}
	if upgrade && (i.cur == nil || i.cur.Config != a.Config || i.cur.AuthToken != a.AuthToken) {
		return i.finish(ctx, cmdID, a, &protocol.Error{Code: protocol.ErrConfigInvalid, Message: "升级必须使用当前生效的配置"})
	}
	if i.cur != nil && a.Digest == i.st.Digest && strings.EqualFold(i.cur.Asset, a.Asset.SHA256) { // 内容相同，只更新修订号与期望状态
		return i.unchanged(ctx, cmdID, a)
	}

	next := source{Kind: a.Kind, Revision: a.Revision, Digest: a.Digest, Version: a.Asset.Version,
		Asset: strings.ToLower(a.Asset.SHA256), Config: a.Config, AuthToken: a.AuthToken}
	if e := i.s.versions.Ensure(ctx, a.Asset, func() { progress("downloading") }); e != nil {
		return i.finish(ctx, cmdID, a, e)
	}
	progress("verifying")
	if e := i.prepare(ctx, next); e != nil {
		return i.finish(ctx, cmdID, a, e)
	}
	method, e := i.swap(ctx, cmdID, a.DesiredState, next, progress, upgrade)
	if e != nil {
		i.noteFailure(ctx, a.Revision, e)
	} else {
		i.s.fault("done")
	}
	return i.result(method), e
}

// unchanged 处理配置已经生效的下发。进程此时启动失败与配置无关，
// 由看护继续重试并体现在状态中，下发本身算成功。
func (i *instance) unchanged(ctx context.Context, cmdID string, a protocol.InstanceApply) (any, *protocol.Error) {
	if err := i.commit(func(st *state) { st.Revision, st.DesiredState = a.Revision, a.DesiredState }); err != nil {
		return i.result("none"), internal("保存状态", err)
	}
	if a.DesiredState == protocol.DesiredRunning && (i.proc == nil || i.proc.exited()) && strings.EqualFold(a.Asset.SHA256, i.cur.Asset) {
		// 启动不了可能是因为程序文件损坏，趁面板在线时修复。
		if e := i.s.versions.Ensure(ctx, a.Asset, nil); e != nil {
			i.s.Log.Warn("无法确认 frp 程序完好", "instance", i.id, "reason", e.Message)
		}
	}
	e := i.settle(ctx)
	if e != nil && ctx.Err() == nil && a.DesiredState == protocol.DesiredRunning {
		i.s.Log.Warn("配置未变，但 frp 未能运行", "instance", i.id, "reason", e.Message)
		e = nil
	}
	return i.finish(ctx, cmdID, a, e)
}

// finish 保存没有经过切换的下发结果并生成回复。agent 退出导致的失败不保存，由面板重发后重新执行。
func (i *instance) finish(ctx context.Context, cmdID string, a protocol.InstanceApply, e *protocol.Error) (any, *protocol.Error) {
	if e != nil && ctx.Err() != nil {
		return i.result("none"), e
	}
	if err := i.commit(func(st *state) { st.Last = &lastResult{CommandID: cmdID, Method: "none", Error: e} }); err != nil {
		// 不影响本次结果：重发时按同一命令重新执行，得到的也是同样的结果。
		i.s.Log.Warn("命令结果没有写入", "instance", i.id, "error", err)
	}
	i.republish()
	i.noteFailure(ctx, a.Revision, e)
	i.s.fault("done")
	return i.result("none"), e
}

func (i *instance) noteFailure(ctx context.Context, revision int64, e *protocol.Error) {
	if e != nil && ctx.Err() == nil {
		i.note(protocol.LevelError, "config."+string(e.Code), fmt.Sprintf("修订 %d 未生效：%s", revision, e.Message))
	}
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
		// 校验时 token 也用候选目录中的；换入后启动前会按 current 重新生成 config.json。
		err = errors.Join(
			writeJSON(i.path("candidate", "source.json"), next),
			writeFile(i.path("candidate", "token"), []byte(next.AuthToken)),
			i.writeConfig("candidate", "candidate", next, endpoint{Port: 1, User: "zfrp", Password: "verify"}))
	}
	if err == nil {
		err = i.s.fault("candidate")
	}
	if err != nil {
		return internal("写入候选配置", err)
	}
	// frp 的 verify 只检查 token 路径是否为空，不读取内容。
	if got, err := os.ReadFile(i.path("candidate", "token")); err != nil {
		return internal("读取候选 token", err)
	} else if string(got) != next.AuthToken {
		return internal("读取候选 token", errors.New("内容与下发的不一致"))
	}
	ctx, cancel := context.WithTimeout(ctx, i.s.time.verify)
	defer cancel()
	// 不带 -c 时 verify 只提示并返回 0，必须始终传入。
	cmd := exec.CommandContext(ctx, i.s.versions.Path(next.Version, next.Asset, next.Kind), "verify", "-c", i.path("candidate", "config.json"))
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

// swap 换入候选配置并使其生效，失败则恢复。成功时新的修订与命令结果在同一次写入中生效。
func (i *instance) swap(ctx context.Context, cmdID string, desired protocol.DesiredState, next source, progress func(string), upgrade bool) (string, *protocol.Error) {
	progress("switching")
	old := i.cur
	method := "restart"
	switch {
	case desired == protocol.DesiredStopped:
		method = "none"
	case upgrade || old == nil || old.Version != next.Version || old.Asset != next.Asset:
		method = "install"
	case i.proc != nil && !i.proc.exited() && !i.proc.killed && next.Kind == protocol.KindFRPC && sameCommon(*old, next):
		method = "reload"
	}
	// 连接参数变化后必须登录成功才算生效，即使旧连接此时也不通：否则改错了也无从发现。
	// 首次安装没有可以退回的配置，允许 frps 稍后才可用。
	needLogin := old != nil && next.Kind == protocol.KindFRPC && !sameLink(*old, next)
	loginBefore := upgrade && next.Kind == protocol.KindFRPC && i.proc.usable() && i.proc.admin.loggedIn(ctx)
	needLogin = needLogin || loginBefore
	stable := i.s.time.stable
	if upgrade {
		stable = max(stable, i.s.time.upgradeStable)
	}

	err := i.commit(func(st *state) {
		st.Switching = &switching{CommandID: cmdID, Revision: next.Revision, HadPrevious: old != nil, Upgrade: upgrade, Login: loginBefore}
	})
	if err != nil {
		return "none", internal("保存状态", err) // 文件还没有动，留下的标记在恢复时没有作用
	}
	i.pending = &recovery{last: interrupted(cmdID), login: loginBefore}
	i.s.fault("marked")

	err = i.promote(old != nil)
	if err == nil {
		i.cur = &next
		i.s.fault("promoted")
		err = i.activate(ctx, desired, method, needLogin, stable, progress, upgrade) // 从这里开始才可能影响原进程
	}
	if err == nil {
		i.s.fault("activated")
		err = i.commit(func(st *state) {
			st.Revision, st.Digest, st.Version, st.DesiredState = next.Revision, next.Digest, next.Version, desired
			st.Switching, st.Last = nil, &lastResult{CommandID: cmdID, Method: method}
		})
		if err == nil {
			i.pending, i.crashes = nil, 0
			i.republish()
			return method, nil
		}
		// 不能确定磁盘上是哪一份，不能当作已生效。
		i.pending.mark = true
		err = fmt.Errorf("保存状态: %w", err)
	}
	if ctx.Err() != nil {
		return method, internal("切换中断", ctx.Err()) // 保留切换标记，下次启动时恢复
	}
	return method, i.rollback(ctx, method, old, next, err)
}

// promote 将 current 改名为 previous，candidate 改名为 current。
func (i *instance) promote(hadCurrent bool) error {
	if err := i.s.fault("promote"); err != nil {
		return err
	}
	if err := i.trash("previous"); err != nil {
		return err
	}
	if hadCurrent {
		if err := os.Rename(i.path("current"), i.path("previous")); err != nil {
			return err
		}
	} else if err := i.trash("current"); err != nil { // 只可能是无法识别的残留
		return err
	}
	if err := i.s.fault("renamed"); err != nil {
		return err
	}
	if err := os.Rename(i.path("candidate"), i.path("current")); err != nil {
		return err
	}
	if err := i.s.fault("promote-sync"); err != nil {
		return err
	}
	return syncDir(i.dir)
}

func (i *instance) activate(ctx context.Context, desired protocol.DesiredState, method string, needLogin bool, stable time.Duration, progress func(string), upgrade bool) error {
	if desired == protocol.DesiredStopped {
		i.pending.reach = replaced
		if err := i.stopProcess(); err != nil {
			return err
		}
		i.publish(protocol.StateStopped, "")
		return nil
	}
	progress("checking")
	if method == "reload" {
		return i.reload(ctx)
	}
	i.pending.reach = replaced
	if upgrade {
		if err := i.stopProcess(); err != nil {
			return err
		}
		if err := i.s.fault("upgrade-stopped-old"); err != nil {
			return err
		}
	}
	return i.startChecked(ctx, needLogin, stable)
}

// reload 沿用运行中进程的本地端口与口令写入新配置，再通知 frpc 重新加载。
func (i *instance) reload(ctx context.Context) error {
	err := i.s.fault("reload-config")
	if err == nil {
		err = i.writeConfig("current", "current", *i.cur, i.proc.admin)
	}
	if err != nil {
		return err
	}
	i.pending.reach = reloadUnknown
	err = i.s.reload(ctx, i.proc.admin)
	if err == nil || errors.Is(err, errReloadRejected) {
		i.pending.reach = reloadAnswered
	}
	if err != nil {
		return err
	}
	return i.check(ctx, false, i.s.time.stable)
}

// rollback 恢复旧文件，再使旧配置重新生效。两步的失败分开处理：
// 文件没有恢复时保留切换标记与两份文件并停止其他操作；只是旧进程没起来，则由看护按退避继续启动。
// 原进程没有受影响时只恢复文件；不能确定它在用哪份配置时，先结束它再用旧配置启动。
func (i *instance) rollback(ctx context.Context, method string, old *source, next source, cause error) *protocol.Error {
	reason := next.clean(cause.Error())
	if old != nil {
		reason = old.clean(reason)
	}
	i.s.Log.Warn("新配置未能生效，正在恢复", "instance", i.id, "revision", next.Revision, "reason", reason)
	i.s.fault("rollback")
	last := &i.pending.last
	last.Method = method
	if old == nil {
		if err := i.stopProcess(); err != nil {
			reason += "；" + err.Error()
		}
	}
	if err := i.restore(); err != nil {
		last.Error = &protocol.Error{Code: protocol.ErrRollbackFailed,
			Message: reason + "；旧配置未能恢复，两份配置都已保留，将继续重试：" + err.Error()}
		i.publish(protocol.StateFailed, last.Error.Message)
		i.poke()
		return last.Error
	}
	i.s.fault("restored")

	if old == nil {
		last.Error = &protocol.Error{Code: protocol.ErrRolledBack, Message: "首次启动失败，已停止：" + reason}
		i.publish(protocol.StateFailed, reason)
	} else if i.pending.reach == untouched && i.proc.usable() {
		last.Error = &protocol.Error{Code: protocol.ErrRolledBack, Message: "没有切换到新配置，frp 未受影响。原因：" + reason}
	} else if err := i.revive(ctx); err != nil {
		if ctx.Err() != nil {
			return internal("切换中断", ctx.Err())
		}
		if i.proc != nil && i.proc.exited() && !i.proc.killed {
			i.crashed()
		}
		last.Error = &protocol.Error{Code: protocol.ErrRollbackFailed, Message: reason + "；已恢复旧配置，但 frp 未能启动，将继续重试：" + old.clean(err.Error())}
	} else {
		last.Error = &protocol.Error{Code: protocol.ErrRolledBack, Message: "已恢复上一份配置。原因：" + reason}
	}
	e := last.Error
	if err := i.recover(); err != nil {
		i.s.Log.Warn("恢复结果没有写入，将继续重试", "instance", i.id, "error", err)
	}
	i.republish()
	return e
}

// revive 使恢复后的配置重新生效。
func (i *instance) revive(ctx context.Context) error {
	if i.st.DesiredState == protocol.DesiredStopped {
		if err := i.stopProcess(); err != nil {
			return err
		}
		i.publish(protocol.StateStopped, "")
		return nil
	}
	if i.pending.reach == reloadAnswered && i.proc.usable() && i.reload(ctx) == nil {
		return nil
	}
	return i.startChecked(ctx, i.pending.login, i.s.time.stable)
}

// settle 让进程符合已保存的期望状态，不改变配置。
func (i *instance) settle(ctx context.Context) *protocol.Error {
	if i.st.DesiredState == protocol.DesiredStopped {
		if err := i.stopProcess(); err != nil {
			return internal("停止失败", err)
		}
		i.crashes = 0
		i.publish(protocol.StateStopped, "")
		return nil
	}
	if i.proc != nil && !i.proc.exited() && !i.proc.killed && i.alive(ctx) {
		i.running(ctx)
		return nil
	}
	i.crashes, i.retryAt = 0, time.Time{}
	if err := i.startChecked(ctx, false, i.s.time.stable); err != nil {
		if ctx.Err() == nil && i.proc != nil && i.proc.exited() && !i.proc.killed {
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
	if err := i.resume(ctx); err != nil {
		return i.snapshot(), unrecovered(err)
	}
	resumed, e := i.begin(cmdID, c.Seq, func(st *state) {
		if i.cur != nil {
			st.DesiredState = desired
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
		if err := i.stopProcess(); err != nil {
			return i.snapshot(), internal("停止失败", err)
		}
	}
	e = i.settle(ctx)
	i.poke()
	return i.snapshot(), e
}
