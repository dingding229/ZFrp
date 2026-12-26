package link

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/agent/state"
	"github.com/dingding229/ZFrp/backend/internal/id"
	"github.com/dingding229/ZFrp/backend/internal/node/nodetest"
)

var fast = timing{
	dial: 2 * time.Second, write: 2 * time.Second, hello: 2 * time.Second,
	backoffMin: 10 * time.Millisecond, backoffMax: 50 * time.Millisecond, stable: time.Minute,
	rejected: time.Hour, replaced: time.Hour,
	resend: 200 * time.Millisecond, status: time.Hour, heartbeatOverride: 50 * time.Millisecond,
}

// device 模拟一台设备：状态目录在多次启动之间保留。
type device struct {
	t    *testing.T
	dir  state.Dir
	url  string
	code string
	cfg  func(*Link)

	link   *Link
	cancel context.CancelFunc
	done   chan error
}

func newLink(t *testing.T, dir state.Dir, panel, code string) *Link {
	t.Helper()
	u, err := url.Parse(panel)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelDebug})).With("side", "agent")
	l, err := New(Options{Log: log, Dir: dir, PanelURL: u, EnrollCode: code, Hostname: "h", OS: "linux", Arch: "amd64", Version: "t", BootID: id.New("boot")})
	if err != nil {
		t.Fatal(err)
	}
	l.timing = fast
	return l
}

func newDevice(t *testing.T, panel, code string, cfg func(*Link)) *device {
	t.Helper()
	dir, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d := &device{t: t, dir: dir, url: panel, code: code, cfg: cfg}
	t.Cleanup(d.stop)
	return d
}

func (d *device) start() *device {
	d.t.Helper()
	d.link = newLink(d.t, d.dir, d.url, d.code)
	d.link.Capability(protocol.CapFRPC)
	if d.cfg != nil {
		d.cfg(d.link)
	}
	ctx, cancel := context.WithCancel(context.Background())
	d.cancel, d.done = cancel, make(chan error, 1)
	go func(l *Link, done chan error) { done <- l.Run(ctx) }(d.link, d.done)
	return d
}

func (d *device) stop() {
	if d.cancel == nil {
		return
	}
	d.cancel()
	if err := <-d.done; err != nil {
		d.t.Errorf("Run: %v", err)
	}
	d.cancel = nil
}

func (d *device) nodeID() string { return d.link.identity().NodeID }

func (d *device) online(p *nodetest.Panel) *device {
	d.t.Helper()
	eventually(d.t, "节点在线", func() bool { return p.Node.Online(d.nodeID()) })
	return d
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("超时：%s", what)
}

// proxy 是可以随时切断的网络。
type proxy struct {
	url    string
	target string
	ln     net.Listener

	mu    sync.Mutex
	down  bool
	conns map[net.Conn]bool
}

func newProxy(t *testing.T, target string) *proxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &proxy{url: "http://" + ln.Addr().String(), target: strings.TrimPrefix(target, "http://"), ln: ln, conns: map[net.Conn]bool{}}
	go p.serve()
	t.Cleanup(func() { ln.Close(); p.cut() })
	return p
}

func (p *proxy) serve() {
	for {
		in, err := p.ln.Accept()
		if err != nil {
			return
		}
		out, err := net.Dial("tcp", p.target)
		if err != nil || !p.add(in, out) {
			in.Close()
			if out != nil {
				out.Close()
			}
			continue
		}
		pipe := func(dst, src net.Conn) {
			io.Copy(dst, src)
			dst.Close()
			src.Close()
		}
		go pipe(in, out)
		go pipe(out, in)
	}
}

func (p *proxy) add(conns ...net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range conns {
		p.conns[c] = true
	}
	return !p.down
}

// cut 断开所有连接并拒绝新连接，直到 restore。
func (p *proxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = true
	for c := range p.conns {
		c.Close()
	}
	clear(p.conns)
}

func (p *proxy) restore() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = false
}
