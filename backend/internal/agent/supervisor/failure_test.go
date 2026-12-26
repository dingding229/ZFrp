package supervisor

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin/frptest"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

var errInjected = errors.New("注入的错误")

// injector 在指定位置返回错误或执行动作。
type injector struct {
	mu     sync.Mutex
	fail   map[string]int // 剩余次数，负数为一直失败
	action map[string]func()
}

func (j *injector) at(point string) error {
	j.mu.Lock()
	act := j.action[point]
	delete(j.action, point)
	j.mu.Unlock()
	if act != nil {
		act()
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	n := j.fail[point]
	if n == 0 {
		return nil
	}
	if n > 0 {
		j.fail[point]--
	}
	return errInjected
}

func (j *injector) set(point string, times int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.fail == nil {
		j.fail = map[string]int{}
	}
	j.fail[point] = times
}

// once 在下一次到达 point 时执行 f。
func (j *injector) once(point string, f func()) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.action == nil {
		j.action = map[string]func(){}
	}
	j.action[point] = f
}

// solo 是一台单独的 frps，修订 1 监听 portA，修订 2 改用 portB。
type solo struct {
	*agentUnderTest
	asset        protocol.Asset
	portA, portB int
}

func newSolo(t *testing.T, setup ...func(*agentUnderTest)) *solo {
	t.Helper()
	s := &solo{asset: frptest.Asset(t), portA: frptest.Port(t), portB: frptest.Port(t)}
	s.agentUnderTest = startAgent(t, t.TempDir(), setup...)
	s.mustApply(s.config(1, s.portA))
	return s
}

func (s *solo) config(rev int64, port int) protocol.InstanceApply {
	return command("ins_s", protocol.KindFRPS, rev, s.asset, obj{"bindAddr": "127.0.0.1", "bindPort": port})
}

func (s *solo) reopen() {
	s.stop()
	s.agentUnderTest = startAgent(s.t, s.Dir)
}

func open(port int) bool {
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
	if err == nil {
		c.Close()
	}
	return err == nil
}

// onFirst 确认实例确实在运行修订 1：上报、磁盘与实际监听的端口三者一致。
func (s *solo) onFirst(what string) {
	s.t.Helper()
	frptest.Eventually(s.t, what, func() bool {
		r := s.report("ins_s")
		return r.State == protocol.StateRunning && r.AppliedRevision == 1 && open(s.portA) && !open(s.portB)
	})
	var src source
	if err := readJSON(filepath.Join(s.Dir, "instances", "ins_s", "current", "source.json"), &src); err != nil || src.Revision != 1 {
		s.t.Fatalf("磁盘上的当前配置是修订 %d: %v", src.Revision, err)
	}
}

func listen(t *testing.T, port int) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

// 恢复文件时出错：两份配置都保留，拒绝新的下发，排除故障后自动恢复，重启后也能恢复。
func TestRollbackFileFailure(t *testing.T) {
	t.Parallel()
	for _, point := range []string{"restore-current", "restore-previous", "restore-sync"} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/重启=%v", point, restart), func(t *testing.T) {
				t.Parallel()
				s := newSolo(t)
				busy := listen(t, 0).Addr().(*net.TCPAddr).Port
				s.inject.set(point, -1)
				r, e := s.apply(s.config(2, busy))
				wantCode(t, e, protocol.ErrRollbackFailed)
				if r.Report.State != protocol.StateFailed || r.Report.AppliedRevision != 1 {
					t.Fatalf("恢复失败后的状态不正确: %+v", r.Report)
				}
				_, e = s.apply(s.config(3, s.portB))
				wantCode(t, e, protocol.ErrRollbackFailed)
				if open(s.portB) || s.report("ins_s").HighestRevision != 2 {
					t.Fatal("恢复完成之前执行了新的下发")
				}
				if restart {
					s.reopen()
				} else {
					s.inject.set(point, 0)
				}
				s.onFirst("恢复到修订 1")
				s.mustApply(s.config(4, s.portB))
				if !open(s.portB) {
					t.Fatal("恢复后应能继续下发")
				}
			})
		}
	}
}

// 新配置已在运行但最终状态写不下去：不能当作已生效。saved 表示内容可能已经落盘。
func TestTerminalStateFailure(t *testing.T) {
	t.Parallel()
	for _, point := range []string{"save", "saved"} {
		t.Run(point+"/一次", func(t *testing.T) {
			t.Parallel()
			s := newSolo(t)
			s.inject.once("activated", func() { s.inject.set(point, 1) })
			_, e := s.apply(s.config(2, s.portB))
			wantCode(t, e, protocol.ErrRolledBack)
			s.onFirst("恢复到修订 1")
			s.reopen()
			s.onFirst("重启后仍是修订 1")
		})
		t.Run(point+"/持续", func(t *testing.T) {
			t.Parallel()
			s := newSolo(t)
			s.inject.once("activated", func() { s.inject.set(point, -1) })
			r, e := s.apply(s.config(2, s.portB))
			wantCode(t, e, protocol.ErrRollbackFailed)
			if r.Report.AppliedRevision != 1 || r.Report.State != protocol.StateFailed {
				t.Fatalf("状态没有写入却报告已生效: %+v", r.Report)
			}
			s.reopen()
			s.onFirst("重启后恢复到修订 1")
		})
	}
	// 切换中改名失败，恢复正常进行。
	t.Run("renamed", func(t *testing.T) {
		t.Parallel()
		s := newSolo(t)
		s.inject.set("renamed", 1)
		_, e := s.apply(s.config(2, s.portB))
		wantCode(t, e, protocol.ErrRolledBack)
		s.onFirst("恢复到修订 1")
	})
}

// 文件已恢复但旧进程起不来：如实上报，由看护继续启动，并且可以接受新的下发。
func TestRollbackProcessFailureKeepsRetrying(t *testing.T) {
	t.Parallel()
	s := newSolo(t)
	busy := listen(t, 0).Addr().(*net.TCPAddr).Port
	var blocker net.Listener
	s.inject.once("restored", func() { blocker = listen(t, s.portA) })
	_, e := s.apply(s.config(2, busy))
	wantCode(t, e, protocol.ErrRollbackFailed)
	var st state
	if err := readJSON(filepath.Join(s.Dir, "instances", "ins_s", "state.json"), &st); err != nil || st.Switching != nil || st.Revision != 1 {
		t.Fatalf("文件已恢复，切换应当结束: %+v %v", st, err)
	}
	blocker.Close()
	s.onFirst("端口释放后旧配置自动恢复运行")
}

func TestFirstInstallCleanupFailure(t *testing.T) {
	t.Parallel()
	asset, port := frptest.Asset(t), frptest.Port(t)
	a := startAgent(t, t.TempDir())
	busy := listen(t, 0).Addr().(*net.TCPAddr).Port
	cfg := func(rev int64, port int) protocol.InstanceApply {
		return command("ins_s", protocol.KindFRPS, rev, asset, obj{"bindAddr": "127.0.0.1", "bindPort": port})
	}
	a.inject.set("restore-current", -1)
	_, e := a.apply(cfg(1, busy))
	wantCode(t, e, protocol.ErrRollbackFailed)
	a.inject.set("restore-current", 0)
	frptest.Eventually(t, "失败的配置被清除", func() bool {
		_, err := os.Stat(filepath.Join(a.Dir, "instances", "ins_s", "current"))
		return errors.Is(err, fs.ErrNotExist)
	})
	if r := a.report("ins_s"); r.AppliedRevision != 0 || a.pid("ins_s") != 0 {
		t.Fatalf("首次安装失败后仍有配置: %+v", r)
	}
	a.mustApply(cfg(2, port))
}

// 磁盘内容与记录不符时不能运行，也不能丢掉序号。
func TestDamagedCurrentIsNotTrusted(t *testing.T) {
	t.Parallel()
	s := newSolo(t)
	s.mustApply(s.config(2, s.portA)) // 内容相同，只推进修订号：source.json 仍记着修订 1
	s.reopen()
	frptest.Eventually(t, "修订号不同但内容一致，正常启动", func() bool {
		r := s.report("ins_s")
		return r.State == protocol.StateRunning && r.AppliedRevision == 2
	})
	s.stop()
	file := filepath.Join(s.Dir, "instances", "ins_s", "current", "source.json")
	var src source
	if err := readJSON(file, &src); err != nil {
		t.Fatal(err)
	}
	src.Config = strings.Replace(src.Config, fmt.Sprint(s.portA), fmt.Sprint(s.portB), 1)
	if err := writeJSON(file, src); err != nil {
		t.Fatal(err)
	}
	highest := s.report("ins_s").HighestSeq
	s.reopen()
	frptest.Eventually(t, "上报损坏", func() bool { return s.hasEvent("config.damaged") })
	if r := s.report("ins_s"); r.State != protocol.StateFailed || r.AppliedDigest != "" || r.HighestSeq != highest || s.pid("ins_s") != 0 || open(s.portB) {
		t.Fatalf("运行了与记录不符的配置: %+v", r)
	}
	s.mustApply(s.config(3, s.portA))
	if !open(s.portA) {
		t.Fatal("重新下发后应恢复")
	}
}

// 移除之后又重新建立的实例，不能被重放的旧移除命令删掉。
func TestReplayedRemoveKeepsNewerInstance(t *testing.T) {
	t.Parallel()
	s := newSolo(t)
	old := protocol.InstanceRemove{InstanceID: "ins_s", Seq: lastSeq.Add(1)}
	if _, e := s.exec("cmd_rm", protocol.TypeInstanceRemove, old); e != nil {
		t.Fatal(e)
	}
	s.mustApply(s.config(2, s.portA))
	for range 2 {
		before, pid := s.report("ins_s"), s.pid("ins_s")
		raw, e := s.exec("cmd_rm", protocol.TypeInstanceRemove, old)
		wantCode(t, e, protocol.ErrStaleRevision)
		var got protocol.InstanceReport
		json.Unmarshal(raw, &got)
		after := s.report("ins_s")
		if got.HighestSeq != before.HighestSeq || after.Epoch != before.Epoch || after.AppliedRevision != 2 || s.pid("ins_s") != pid || !open(s.portA) {
			t.Fatalf("旧的移除命令影响了新实例: %+v -> %+v", before, after)
		}
		if _, err := os.Stat(filepath.Join(s.Dir, "instances", "ins_s", "current", "source.json")); err != nil {
			t.Fatal(err)
		}
		s.reopen() // 重启后同样
		frptest.Eventually(t, "重启后运行", func() bool { return s.report("ins_s").State == protocol.StateRunning })
	}
}

func TestRemoveResumesAfterDeleteFailure(t *testing.T) {
	t.Parallel()
	s := newSolo(t)
	stage := func() removalStage {
		var graves map[string]tombstone
		if err := readJSON(s.gravesPath(), &graves); err != nil {
			t.Fatal(err)
		}
		return graves["ins_s"].Stage
	}
	s.inject.set("purge", -1)
	remove := protocol.InstanceRemove{InstanceID: "ins_s", Seq: lastSeq.Add(1)}
	_, e := s.exec("cmd_rm", protocol.TypeInstanceRemove, remove)
	wantCode(t, e, protocol.ErrInternal)
	if stage() != stageRemoving || open(s.portA) {
		t.Fatalf("删除失败时应保持 %s 且进程已停止", stageRemoving)
	}
	_, e = s.apply(s.config(2, s.portA)) // 删除完成之前不能重新建立
	wantCode(t, e, protocol.ErrInternal)
	time.Sleep(5 * testTiming.poll)
	if open(s.portA) {
		t.Fatal("正在移除的实例被重新启动")
	}
	s.inject.set("purge", 0)
	for range 2 { // 继续删除与重复到达，结果相同
		raw, e := s.exec("cmd_rm", protocol.TypeInstanceRemove, remove)
		var r protocol.InstanceReport
		if json.Unmarshal(raw, &r); e != nil || r.State != protocol.StateStopped || r.HighestSeq != remove.Seq || r.HighestRevision != 1 || stage() != stageDone {
			t.Fatalf("继续移除: %+v %v", r, e)
		}
	}
	// 墓碑优先于残留目录，无论其中的期望状态是什么。
	dir := filepath.Join(s.Dir, "instances", "ins_s")
	if err := errors.Join(os.Mkdir(dir, 0o700), writeJSON(filepath.Join(dir, "state.json"),
		state{Kind: protocol.KindFRPS, DesiredState: protocol.DesiredRunning, HighestSeq: remove.Seq})); err != nil {
		t.Fatal(err)
	}
	s.reopen()
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) || len(s.Reports()) != 0 {
		t.Fatalf("残留目录没有清除: %v", err)
	}
}

// 旧连接本来就没登录时改错连接参数，同样必须验证，不能算已生效。
func TestLinkChangeIsVerifiedWhileServerDown(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	l.control("ins_s", protocol.ActionStop)
	l.control("ins_c", protocol.ActionRestart) // 新进程从未登录过
	r, e := l.apply(l.frpc(2, func(c obj) { c["serverPort"] = frptest.Port(t) }))
	wantCode(t, e, protocol.ErrRolledBack)
	if r.Report.AppliedRevision != 1 {
		t.Fatalf("未经验证的连接参数生效了: %+v", r.Report)
	}
	l.control("ins_s", protocol.ActionStart)
	l.tunnelWorks("A", l.remoteA)
}

// idleFrp 打包一个不监听任何端口、但一直运行的假 frp。
func idleFrp(t *testing.T) protocol.Asset {
	t.Helper()
	const script = "#!/bin/sh\n[ \"$1\" = verify ] && exit 0\nexec sleep 600\n"
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range []string{"frps", "frpc"} {
		if err := tw.WriteHeader(&tar.Header{Name: "frp/" + name, Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(script))}); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(script))
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write(buf.Bytes()) }))
	t.Cleanup(srv.Close)
	sum := sha256.Sum256(buf.Bytes())
	return protocol.Asset{Version: "9.9.9", FileName: "frp.tar.gz", URL: srv.URL, SHA256: hex.EncodeToString(sum[:])}
}

// 本地端口被其他程序占用时，对方返回 200 不代表 frp 已就绪。
func TestForeignListenerIsNotReady(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{"裸 200": "ok", "内容相仿但不校验口令": `{"version":"0.72.1"}`} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body) }))
			defer foreign.Close()
			a := startAgent(t, t.TempDir(), func(a *agentUnderTest) {
				a.time.ready = time.Second
				a.pickPort = func(func(int) bool) (int, error) { return foreign.Listener.Addr().(*net.TCPAddr).Port, nil }
			})
			r, e := a.apply(command("ins_s", protocol.KindFRPS, 1, idleFrp(t), obj{"bindPort": 1234}))
			wantCode(t, e, protocol.ErrRolledBack)
			if r.Report.AppliedRevision != 0 {
				t.Fatalf("把其他程序当成了 frp: %+v", r.Report)
			}
		})
	}
}

func TestReadinessIsRecheckedBeforeCommit(t *testing.T) {
	t.Parallel()
	s := newSolo(t, func(a *agentUnderTest) { a.time.ready, a.time.term = 2*time.Second, 300*time.Millisecond })
	s.inject.once("ready", func() { // 首次探测成功后立即失去响应；此时由执行下发的协程持有 op
		s.Supervisor.mu.Lock()
		i := s.instances["ins_s"]
		s.Supervisor.mu.Unlock()
		if err := syscall.Kill(i.proc.pid, syscall.SIGSTOP); err != nil {
			t.Error(err)
		}
	})
	_, e := s.apply(s.config(2, s.portB))
	wantCode(t, e, protocol.ErrRolledBack)
	s.onFirst("恢复到修订 1")
}

// 进程无法结束时：不启动替代进程，不删除文件，能结束之后继续。
func TestUnkillableProcess(t *testing.T) {
	t.Parallel()
	var stuck atomic.Bool
	s := newSolo(t, func(a *agentUnderTest) {
		a.time.term, a.time.kill = 200*time.Millisecond, 200*time.Millisecond
		send := a.signal
		a.signal = func(p *process, sig syscall.Signal) {
			if !stuck.Load() {
				send(p, sig)
			}
		}
	})
	t.Cleanup(func() { stuck.Store(false) })
	pid := s.pid("ins_s")
	stuck.Store(true)
	r, e := s.apply(s.config(2, s.portB))
	wantCode(t, e, protocol.ErrRollbackFailed)
	if s.pid("ins_s") != pid || processes(s.Dir) != 1 || r.Report.State != protocol.StateFailed || !strings.Contains(e.Message, fmt.Sprint(pid)) {
		t.Fatalf("旧进程未退出时启动了替代进程: %+v %v", r.Report, e)
	}
	stuck.Store(false)
	s.onFirst("旧进程结束后按修订 1 重新启动")

	stuck.Store(true)
	remove := protocol.InstanceRemove{InstanceID: "ins_s", Seq: lastSeq.Add(1)}
	_, e = s.exec("cmd_rm", protocol.TypeInstanceRemove, remove)
	wantCode(t, e, protocol.ErrInternal)
	if _, err := os.Stat(filepath.Join(s.Dir, "instances", "ins_s", "state.json")); err != nil || s.grave("ins_s").Stage != stageRemoving {
		t.Fatalf("进程未退出时不应删除文件: %v", err)
	}
	stuck.Store(false)
	if _, e := s.exec("cmd_rm", protocol.TypeInstanceRemove, remove); e != nil || processes(s.Dir) != 0 {
		t.Fatalf("继续移除: %v", e)
	}
}

func TestCandidateTokenIsChecked(t *testing.T) {
	t.Parallel()
	s := newSolo(t)
	dir, pid := filepath.Join(s.Dir, "instances", "ins_s", "candidate"), s.pid("ins_s")
	s.inject.once("candidate", func() {
		var cfg struct {
			Auth struct {
				TokenSource struct{ File struct{ Path string } }
			}
		}
		if err := readJSON(filepath.Join(dir, "config.json"), &cfg); err != nil || cfg.Auth.TokenSource.File.Path != filepath.Join(dir, "token") {
			t.Errorf("校验用的不是候选 token: %q %v", cfg.Auth.TokenSource.File.Path, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "token"), []byte("被改动"), 0o600); err != nil {
			t.Error(err)
		}
	})
	_, e := s.apply(s.config(2, s.portB))
	wantCode(t, e, protocol.ErrInternal)
	if s.pid("ins_s") != pid || !open(s.portA) {
		t.Fatal("候选 token 有误时影响了运行中的进程")
	}
}

// 重装 frp 时中断：面板离线也能用原来的程序启动。
func TestStartsOfflineAfterInterruptedReinstall(t *testing.T) {
	t.Parallel()
	s := newSolo(t)
	s.stop()
	release := filepath.Dir(s.versions.Path(s.asset.Version, s.asset.SHA256, protocol.KindFRPS))
	if err := os.Rename(release, release+".old"); err != nil {
		t.Fatal(err)
	}
	s.agentUnderTest = startAgent(t, s.Dir)
	s.onFirst("离线启动")
}

func TestProxyErrorsAreCleaned(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"tcp":[{"name":"tun_a","status":"start error","err":"拒绝 hush-token"}]}`)
	}))
	defer srv.Close()
	s, err := New(Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	i := s.newInstance("ins_c")
	i.st.Kind, i.cur = protocol.KindFRPC, &source{AuthToken: "hush-token", Config: "{}"}
	i.proc = &process{started: time.Now(), admin: endpoint{Port: srv.Listener.Addr().(*net.TCPAddr).Port}}
	i.running(t.Context())
	if p := i.snapshot().Proxies; len(p) != 1 || p[0].Error != "拒绝 ***" {
		t.Fatalf("隧道错误没有脱敏: %+v", p)
	}
}

// reload 没有答复时，不能靠再次 reload 撤销：frpc 可能已读入新配置、稍后才应用。
func TestUnansweredReload(t *testing.T) {
	t.Parallel()
	b := frptest.Echo(t, "B")
	replace := func(remote int) func(obj) {
		return func(c obj) { c["proxies"] = []any{tcpProxy("tun_b", b, remote)} }
	}
	check := func(l *lab, pid, remoteB int) {
		l.t.Helper()
		r, e := l.apply(l.frpc(2, replace(remoteB)))
		wantCode(l.t, e, protocol.ErrRolledBack)
		if r.Report.AppliedRevision != 1 || l.pid("ins_c") == pid {
			l.t.Fatalf("应结束原进程并用旧配置启动: %+v", r.Report)
		}
		l.tunnelWorks("A", l.remoteA)
	}
	t.Run("新配置迟到生效", func(t *testing.T) {
		t.Parallel()
		l := newLab(t)
		pid, remoteB := l.pid("ins_c"), frptest.Port(t)
		file := filepath.Join(l.Dir, "instances", "ins_c", "current", "config.json")
		var late func()
		l.reload = func(ctx context.Context, e endpoint) error {
			if late != nil {
				return e.reload(ctx)
			}
			loaded, err := os.ReadFile(file)
			if err != nil {
				t.Error(err)
			}
			late = func() { // 向原进程补上它已读入、但还没有应用的内容
				now, err := os.ReadFile(file)
				if err := errors.Join(err, os.WriteFile(file, loaded, 0o600)); err != nil {
					t.Error(err)
				}
				e.reload(context.Background())
				if err := os.WriteFile(file, now, 0o600); err != nil {
					t.Error(err)
				}
			}
			return errReloadUnknown
		}
		check(l, pid, remoteB)
		late()
		time.Sleep(time.Second)
		if got := frptest.Read(remoteB); got != "" {
			t.Fatalf("已回滚的配置随后又生效了: %q", got)
		}
		l.tunnelWorks("A", l.remoteA)
	})
	t.Run("进程失去响应", func(t *testing.T) {
		t.Parallel()
		l := newLab(t)
		l.time.term = 300 * time.Millisecond
		pid := l.pid("ins_c")
		l.reload = func(ctx context.Context, e endpoint) error {
			if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
				t.Error(err)
			}
			return e.reload(ctx)
		}
		check(l, pid, frptest.Port(t))
	})
	t.Run("暂时无法确认原进程退出", func(t *testing.T) {
		t.Parallel()
		var blocked atomic.Bool
		defer blocked.Store(false)
		l := newLab(t, func(a *agentUnderTest) {
			a.time.term, a.time.kill = 20*time.Millisecond, 20*time.Millisecond
			a.signal = func(p *process, sig syscall.Signal) {
				if !blocked.Load() {
					_ = p.cmd.Process.Signal(sig)
				}
			}
			a.reload = func(context.Context, endpoint) error {
				blocked.Store(true)
				return errReloadUnknown
			}
		})
		pid := l.pid("ins_c")
		_, e := l.apply(l.frpc(2, replace(frptest.Port(t))))
		wantCode(t, e, protocol.ErrRollbackFailed)
		l.op("ins_c", func(i *instance) {
			if i.proc == nil || i.proc.exited() || i.proc.pid != pid || i.pending == nil || i.pending.files || i.st.Switching == nil {
				t.Fatal("原进程尚未退出，不能恢复文件或清除切换标记")
			}
			for dir, want := range map[string]int64{"current": 2, "previous": 1} {
				var src source
				if err := readJSON(i.path(dir, "source.json"), &src); err != nil || src.Revision != want {
					t.Errorf("%s 应保留修订 %d，实际修订 %d：%v", dir, want, src.Revision, err)
				}
			}
		})
		blocked.Store(false)
		frptest.Eventually(t, "看护确认原进程退出后恢复旧配置", func() bool {
			r := l.report("ins_c")
			return r.State == protocol.StateRunning && r.AppliedRevision == 1 && l.pid("ins_c") != pid
		})
		l.tunnelWorks("A", l.remoteA)
	})
	t.Run("明确拒绝", func(t *testing.T) {
		t.Parallel()
		l := newLab(t)
		pid, calls := l.pid("ins_c"), 0
		l.reload = func(ctx context.Context, e endpoint) error {
			if calls++; calls == 1 {
				return fmt.Errorf("%w（HTTP 400）", errReloadRejected)
			}
			return e.reload(ctx)
		}
		_, e := l.apply(l.frpc(2, replace(frptest.Port(t))))
		wantCode(t, e, protocol.ErrRolledBack)
		if l.pid("ins_c") != pid || calls != 2 {
			t.Fatalf("得到明确答复后不必重启进程，reload %d 次", calls)
		}
		l.tunnelWorks("A", l.remoteA)
	})
}

func TestReloadErrorHidesResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "响应中的口令 hush", http.StatusBadRequest)
	}))
	e := endpoint{Port: srv.Listener.Addr().(*net.TCPAddr).Port}
	if err := e.reload(t.Context()); !errors.Is(err, errReloadRejected) || strings.Contains(err.Error(), "hush") {
		t.Fatalf("%v", err)
	}
	srv.Close()
	if err := e.reload(t.Context()); err != errReloadUnknown {
		t.Fatalf("%v", err)
	}
}

// 还没有通知或停止原进程就失败：只恢复文件，进程不受影响。
func TestFailureBeforeActivationKeepsProcess(t *testing.T) {
	t.Parallel()
	for _, point := range []string{"promote", "renamed", "promote-sync"} {
		for _, stuck := range []bool{false, true} { // 文件是否需要稍后才能恢复
			t.Run(fmt.Sprintf("%s/稍后恢复=%v", point, stuck), func(t *testing.T) {
				t.Parallel()
				s := newSolo(t)
				epoch, pid := s.report("ins_s").Epoch, s.pid("ins_s")
				s.inject.set(point, 1)
				want := protocol.ErrRolledBack
				if stuck {
					s.inject.set("restore-sync", -1)
					want = protocol.ErrRollbackFailed
				}
				_, e := s.apply(s.config(2, s.portB))
				wantCode(t, e, want)
				if !open(s.portA) || s.pid("ins_s") != pid {
					t.Fatal("新配置没有启用过，却影响了原进程")
				}
				s.inject.set("restore-sync", 0)
				s.onFirst("文件恢复")
				if s.report("ins_s").Epoch != epoch || s.pid("ins_s") != pid {
					t.Fatal("恢复文件时重启了原进程")
				}
				s.mustApply(s.config(3, s.portB))
			})
		}
	}
	t.Run("写入 reload 配置失败", func(t *testing.T) {
		t.Parallel()
		l := newLab(t)
		pid := l.pid("ins_c")
		l.reload = func(context.Context, endpoint) error { t.Error("不应通知 frpc"); return nil }
		l.inject.set("reload-config", 1)
		_, e := l.apply(l.frpc(2, func(c obj) { c["proxies"] = []any{} }))
		wantCode(t, e, protocol.ErrRolledBack)
		if l.pid("ins_c") != pid {
			t.Fatal("原进程被重启")
		}
		l.tunnelWorks("A", l.remoteA)
	})
}

// 墓碑已改名但同步失败：确认之前隔离该实例，之后更新的实例不能在重启时被旧墓碑删除。
func TestUncertainTombstone(t *testing.T) {
	t.Parallel()
	fail := func(t *testing.T, s *solo, point string) protocol.InstanceRemove {
		t.Helper()
		s.inject.set(point, -1)
		rm := protocol.InstanceRemove{InstanceID: "ins_s", Seq: lastSeq.Add(1)}
		_, e := s.exec("cmd_rm", protocol.TypeInstanceRemove, rm)
		wantCode(t, e, protocol.ErrInternal)
		return rm
	}
	t.Run("其实已写入", func(t *testing.T) {
		t.Parallel()
		s := newSolo(t)
		pid := s.pid("ins_s")
		rm := fail(t, s, "bury-sync")
		_, e := s.apply(s.config(2, s.portB))
		wantCode(t, e, protocol.ErrInternal)
		if s.pid("ins_s") != pid || !open(s.portA) || s.report("ins_s").HighestRevision != 1 {
			t.Fatal("墓碑确认之前执行了新的下发")
		}
		s.inject.set("bury-sync", 0)
		s.mustApply(s.config(2, s.portB))
		for range 2 {
			frptest.Eventually(t, "新实例运行", func() bool {
				return s.report("ins_s").State == protocol.StateRunning && open(s.portB) && !open(s.portA)
			})
			_, e = s.exec("cmd_rm", protocol.TypeInstanceRemove, rm)
			wantCode(t, e, protocol.ErrStaleRevision)
			s.reopen()
		}
	})
	t.Run("没有写入", func(t *testing.T) {
		t.Parallel()
		s := newSolo(t)
		pid := s.pid("ins_s")
		fail(t, s, "bury")
		s.mustApply(s.config(2, s.portA))
		if s.pid("ins_s") != pid {
			t.Fatal("墓碑没有写入，原实例不应受影响")
		}
	})
	t.Run("一次出错后确认成功", func(t *testing.T) {
		t.Parallel()
		s := newSolo(t)
		s.inject.set("bury-sync", 1)
		if _, e := s.exec("cmd_rm", protocol.TypeInstanceRemove, protocol.InstanceRemove{InstanceID: "ins_s", Seq: lastSeq.Add(1)}); e != nil || open(s.portA) {
			t.Fatalf("应完成移除: %v", e)
		}
	})
	// 磁盘上留有较旧的 removing 墓碑，无论它是怎么来的。
	t.Run("启动时先比较序号", func(t *testing.T) {
		t.Parallel()
		s := newSolo(t)
		s.stop()
		old := tombstone{Stage: stageRemoving, Kind: protocol.KindFRPS, Seq: s.report("ins_s").HighestSeq - 1, CommandID: "cmd_old"}
		if err := writeJSON(s.gravesPath(), map[string]tombstone{"ins_s": old}); err != nil {
			t.Fatal(err)
		}
		s.agentUnderTest = startAgent(t, s.Dir)
		s.onFirst("较新的实例没有被删除")
	})
}

// 本地接口时好时坏：在同一期限内得出结论，不能一直占住实例，使排队的停止无法执行。
func TestFlappingReadinessIsBounded(t *testing.T) {
	t.Parallel()
	var bad atomic.Int64 // 时好时坏的那个进程的端口
	var good atomic.Bool
	s := newSolo(t)
	s.time.ready = 2 * time.Second
	first := int64(0)
	s.op("ins_s", func(i *instance) { first = int64(i.proc.admin.Port) })
	s.ready = func(ctx context.Context, e endpoint, k protocol.Kind) bool {
		if p := int64(e.Port); p != first && bad.CompareAndSwap(0, p) || p == bad.Load() {
			ok := good.Load()
			good.Store(!ok)
			return !ok && e.ready(ctx, k)
		}
		return e.ready(ctx, k)
	}
	begun, done := make(chan struct{}), make(chan *protocol.Error, 1)
	s.inject.once("ready", func() { close(begun) })
	start := time.Now()
	go func() { _, e := s.apply(s.config(2, s.portB)); done <- e }()
	<-begun
	stopped := make(chan struct{})
	go func() { defer close(stopped); s.control("ins_s", protocol.ActionStop) }()
	select {
	case e := <-done:
		wantCode(t, e, protocol.ErrRolledBack)
	case <-time.After(20 * time.Second):
		bad.Store(-1) // 让它恢复正常，否则清理时会一直等待
		t.Fatalf("检查 %v 仍没有结束", time.Since(start))
	}
	<-stopped
	if r := s.report("ins_s"); r.State != protocol.StateStopped || r.AppliedRevision != 1 || open(s.portA) || open(s.portB) {
		t.Fatalf("排队的停止没有执行: %+v", r)
	}
}
