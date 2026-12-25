package supervisor

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/id"
)

const (
	stopTimeout = 5 * time.Second
	tailBytes   = 4 << 10
)

// process 是一次 frp 进程的运行。
type process struct {
	epoch   string
	started time.Time
	pid     int
	admin   endpoint
	version string
	cmd     *exec.Cmd
	out     *tail
	done    chan struct{} // 进程退出后关闭
	exit    string        // done 关闭后可读
}

// startProcess 启动 frp。onExit 在进程退出后调用一次。
func startProcess(bin, config, dir string, onExit func()) (*process, error) {
	cmd := exec.Command(bin, "-c", config)
	cmd.Dir = dir
	cmd.Env = childEnv()
	cmd.SysProcAttr = sysProcAttr()
	cmd.WaitDelay = 2 * time.Second
	p := &process{epoch: id.New("run"), cmd: cmd, out: &tail{}, done: make(chan struct{})}
	cmd.Stdout, cmd.Stderr = p.out, p.out

	started := make(chan error, 1)
	go func() {
		// Pdeathsig 在创建子进程的线程退出时就会触发，因此该线程必须保留到子进程结束。
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		err := cmd.Start()
		if err == nil {
			p.pid, p.started = cmd.Process.Pid, time.Now().UTC()
		}
		started <- err
		if err != nil {
			return
		}
		_ = cmd.Wait()
		p.exit = cmd.ProcessState.String()
		close(p.done)
		onExit()
	}()
	if err := <-started; err != nil {
		return nil, fmt.Errorf("启动 %s: %w", bin, err)
	}
	return p, nil
}

func (p *process) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// stop 先请求退出，超时后强制结束，返回时进程一定已退出。
func (p *process) stop() {
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(stopTimeout):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

// childEnv 去掉 agent 自身的设置（可能含注册码），其余保留，例如代理与时区。
func childEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "ZFRP_") {
			out = append(out, kv)
		}
	}
	return out
}

// tail 只保留输出的最后一部分，用于说明启动失败的原因。
type tail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if n := len(t.buf) - tailBytes; n > 0 {
		t.buf = append(t.buf[:0], t.buf[n:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}
