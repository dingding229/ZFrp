package stats

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin"
	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin/frptest"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

// Run with the production ./cmd/zfrp binary:
// ZFRP_E2E_BINARY=/absolute/path/to/zfrp go test -count=1 -run '^TestE2ES3Traffic$' ./internal/stats
func TestE2ES3Traffic(t *testing.T) {
	bin := os.Getenv("ZFRP_E2E_BINARY")
	if bin == "" {
		t.Skip("需要正式面板和 agent 二进制")
	}
	b := &trafficSite{t: t, bin: bin, panelDir: t.TempDir(), agentDir: t.TempDir(), setup: rand.Text()}
	b.base = fmt.Sprintf("http://127.0.0.1:%d", frptest.Port(t))
	jar, _ := cookiejar.New(nil)
	b.client = &http.Client{Jar: jar, Timeout: 4 * time.Second}
	panel := b.panel()
	b.call("POST", "/auth/setup", trafficJSON{"setup_token": b.setup, "username": "s3-test", "password": rand.Text()}, 201)
	b.call("GET", "/tunnels", nil, 200)
	// Seed the production agent version store with the verified official
	// archive from the shared test cache; the real agent still verifies it.
	asset := frptest.Asset(t)
	versions, err := frpbin.New(filepath.Join(b.agentDir, "versions"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := versions.Ensure(t.Context(), asset, nil); err != nil {
		t.Fatalf("安装已校验的官方 frp: %+v", err)
	}
	b.call("GET", "/stats/top?by=frps", nil, 200)
	relay := newTrafficRelay(t, b.base)
	code := b.call("POST", "/enrollments", trafficJSON{"node_name": "s3-test", "role": "hybrid"}, 201)["code"].(string)
	// Set an old local midnight just after the first poll and before the
	// second. Replacing the agent's TZif simulates changing /etc/localtime
	// without changing the host clock or any other test process.
	oldMidnight := time.Now().Truncate(time.Second).Add(50 * time.Second)
	oldTZ, _ := testFRPZone(t, oldMidnight)
	newTZ, _ := testFRPZone(t, oldMidnight.Add(12*time.Hour))
	agent := b.agent(relay.URL, code, "TZ="+oldTZ)
	var nodeID string
	awaitTraffic(t, "agent 注册上线", func() bool {
		raw, _ := os.ReadFile(filepath.Join(b.agentDir, "identity.json"))
		var identity struct {
			NodeID string `json:"node_id"`
		}
		_ = json.Unmarshal(raw, &identity)
		nodeID = identity.NodeID
		return nodeID != "" && b.online(nodeID)
	})
	// Replace atomically on the same filesystem. The running agent already
	// initialized time.Local when it formatted its startup logs.
	tzData, err := os.ReadFile(newTZ)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldTZ+".next", tzData, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(oldTZ+".next", oldTZ); err != nil {
		t.Fatal(err)
	}
	tcp := listener(t)
	go trafficTCPBackend(tcp)
	p1 := frptest.Port(t)
	s1, tcp1 := b.tunnel(nodeID, "tcp", port(tcp), p1)
	want1 := trafficTCPExchange(t, p1)
	closedTCP := time.Now()

	httpSink := listener(t)
	wire := make(chan Traffic, 1)
	go trafficHTTPBackend(httpSink, wire)
	p2 := frptest.Port(t)
	s2, http2 := b.tunnel(nodeID, "http", port(httpSink), p2)
	want2 := trafficHTTPExchange(t, p2, wire)
	closedHTTP := time.Now()
	b.awaitTotal(s1, "", want1)
	t.Logf("设备已连接后新建 frps，TCP 双向字节精确一致，关闭后约 %s 观察到入账", time.Since(closedTCP).Round(time.Second))
	b.awaitTotal(s2, "", want2)
	b.awaitTotal(s2, tcp1, Traffic{})
	b.awaitTotal(s1, http2, Traffic{})
	b.awaitTotal(s1, "", want1)
	listed := b.call("GET", "/tunnels?frps_id="+s1, nil, 200)["items"].([]any)
	if len(listed) != 1 {
		t.Fatalf("隧道列表应只含本 frps 的一条隧道: %+v", listed)
	}
	item := listed[0].(map[string]any)
	amount, ok := item["traffic_today"].(map[string]any)
	if item["id"] != tcp1 || !ok || amount["bytes_in"] != float64(want1.BytesIn) || amount["bytes_out"] != float64(want1.BytesOut) {
		t.Fatalf("隧道列表今日流量与实测不同: %+v", item["traffic_today"])
	}
	detail := b.call("GET", "/tunnels/"+tcp1, nil, 200)["traffic_today"]
	if value, ok := detail.(map[string]any); !ok || value["bytes_in"] != float64(want1.BytesIn) || value["bytes_out"] != float64(want1.BytesOut) {
		t.Fatalf("隧道详情今日流量与实测不同: %+v", detail)
	}
	t.Logf("第二台 frps 新建后入账，HTTP 本地传输字节精确一致，两台 frps 不串数据，关闭后约 %s 入账", time.Since(closedHTTP).Round(time.Second))

	if !time.Now().Before(oldMidnight) {
		t.Fatal("未能在旧时区午夜前采到首批数据")
	}
	db, err := store.Open(t.Context(), filepath.Join(b.panelDir, "zfrp.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	awaitTraffic(t, "面板收到旧时区午夜之后的新样本", func() bool {
		var at int64
		q := `SELECT last_sampled_at FROM traffic_streams WHERE frps_id=? AND retired_at IS NULL`
		err := db.QueryRowContext(t.Context(), q, s1).Scan(&at)
		return err == nil && time.UnixMilli(at).After(oldMidnight)
	})
	if got := b.total(s1, ""); got != want1 {
		t.Fatalf("跨旧时区午夜未传输却改变了累计: got %+v, want %+v", got, want1)
	}
	t.Log("运行中的 agent 改时区后新建 frps，实际跨过旧午夜仍不重复计入")

	relay.offline(true)
	awaitTraffic(t, "面板观察到设备断线", func() bool { return !b.online(nodeID) })
	want1.add(trafficTCPExchange(t, p1))
	awaitTraffic(t, "离线样本已持久化", func() bool { return b.queued(tcp1, want1.BytesIn) != "" })
	if got := b.total(s1, ""); got == want1 {
		t.Fatal("离线期间面板不应已经收到样本")
	}
	relay.dropACK.Store(true)
	relay.offline(false)
	b.awaitTotal(s1, "", want1)
	awaitTraffic(t, "收到面板 ACK 但模拟线路丢弃", func() bool { return relay.dropped.Load() > 0 })
	panel(syscall.SIGTERM)
	agent(syscall.SIGKILL)
	replayID := b.queued(tcp1, want1.BytesIn)
	if replayID == "" {
		t.Fatal("未确认样本应该留在磁盘上供重启重发")
	}
	relay.dropACK.Store(false)
	panel = b.panel()
	agent = b.agent(relay.URL, "")
	awaitTraffic(t, "设备重连且已确认重发样本", func() bool {
		_, replayACK := relay.acks.Load(replayID)
		return b.online(nodeID) && replayACK && b.queued(tcp1, want1.BytesIn) == ""
	})
	b.awaitTotal(s1, "", want1)
	b.awaitTotal(s2, "", want2)
	t.Log("断网流量补报；面板重启和 agent 强杀后，未确认样本重放未重复累计")

	before := relay.epoch(s1)
	if before == "" {
		t.Fatal("尚未收到 frps 进程代次")
	}
	b.call("POST", "/instances/"+s1+"/control", trafficJSON{"action": "restart"}, 202)
	awaitTraffic(t, "frps 以新的启动时间恢复", func() bool {
		i := b.call("GET", "/instances/"+s1, nil, 200)
		return i["state"] == "running" && relay.epoch(s1) != "" && relay.epoch(s1) != before
	})
	b.waitPort(p1)
	want1.add(trafficTCPExchange(t, p1))
	b.awaitTotal(s1, "", want1)
	b.awaitTotal(s2, "", want2)
	t.Log("frps 重启后的第一笔新传输只累计新字节")

	b.sql(db, `CREATE TRIGGER s3_fail_batch BEFORE UPDATE OF last_sequence ON traffic_streams BEGIN SELECT RAISE(ABORT,'s3 injected failure'); END`)
	prior := want1
	increment := trafficTCPExchange(t, p1)
	want1.add(increment)
	hellos := relay.hellos.Load()
	awaitTraffic(t, "面板落库失败的样本未被确认", func() bool {
		log, _ := os.ReadFile(b.panelLog)
		return bytes.Contains(log, []byte("s3 injected failure"))
	})
	if !b.online(nodeID) || relay.hellos.Load() != hellos || b.total(s1, "") != prior {
		t.Fatal("流量落库故障使节点断线，或失败事务写入了统计")
	}
	b.sql(db, `DROP TRIGGER s3_fail_batch`)
	b.awaitTotal(s1, "", want1)
	t.Log("统计事务失败不影响在线，故障撤销后自动重试补齐")

	agent(syscall.SIGTERM)
	awaitTraffic(t, "设备已停止", func() bool { return !b.online(nodeID) })
	if err := os.WriteFile(filepath.Join(b.agentDir, "streams.json"), []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	agent = b.agent(relay.URL, "")
	awaitTraffic(t, "流量队列损坏仍可上线", func() bool {
		log, _ := os.ReadFile(b.agentLog)
		return bytes.Contains(log, []byte("流量采集已停用")) && b.online(nodeID)
	})
	b.waitPort(p1)
	trafficTCPExchange(t, p1)
	awaitTraffic(t, "面板收到采集停用节点事件", func() bool {
		events := b.call("GET", "/events?node_id="+nodeID, nil, 200)["items"].([]any)
		count := 0
		for _, item := range events {
			if item.(map[string]any)["type"] == "stats.collection_disabled" {
				count++
			}
		}
		if count > 1 {
			t.Fatal("采集停用事件重复")
		}
		return count == 1
	})
	agent(syscall.SIGTERM)
	panel(syscall.SIGTERM)
	t.Log("设备队列损坏只停用流量采集，官方 frp 的 TCP 隧道继续可用")
}

type trafficJSON map[string]any

type trafficSite struct {
	t                                                        *testing.T
	bin, base, panelDir, agentDir, setup, panelLog, agentLog string
	client                                                   *http.Client
}

func (b *trafficSite) spawn(sub string, env ...string) func(syscall.Signal) {
	b.t.Helper()
	f, err := os.CreateTemp(b.t.TempDir(), sub)
	if err != nil {
		b.t.Fatal(err)
	}
	if sub == "server" {
		b.panelLog = f.Name()
	} else {
		b.agentLog = f.Name()
	}
	cmd := exec.Command(b.bin, sub)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "ZFRP_") && !strings.HasPrefix(entry, "TZ=") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(append(cmd.Env, "TZ=UTC"), env...)
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Start(); err != nil {
		f.Close()
		b.t.Fatal(err)
	}
	f.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var once sync.Once
	stop := func(sig syscall.Signal) {
		once.Do(func() {
			_ = cmd.Process.Signal(sig)
			select {
			case <-done:
			case <-time.After(12 * time.Second):
				_ = cmd.Process.Kill()
				<-done
				b.t.Error("子进程停止超时")
			}
		})
	}
	b.t.Cleanup(func() {
		stop(syscall.SIGTERM)
		if b.t.Failed() {
			raw, _ := os.ReadFile(f.Name())
			b.t.Logf("%s 日志:\n%s", sub, raw)
		}
	})
	return stop
}

func (b *trafficSite) panel() func(syscall.Signal) {
	p := b.spawn("server", "ZFRP_LISTEN="+strings.TrimPrefix(b.base, "http://"), "ZFRP_DATA_DIR="+b.panelDir, "ZFRP_SETUP_TOKEN="+b.setup, "ZFRP_PUBLIC_URL="+b.base)
	awaitTraffic(b.t, "面板 readyz", func() bool {
		r, err := b.client.Get(b.base + "/readyz")
		if err != nil {
			return false
		}
		r.Body.Close()
		return r.StatusCode == 200
	})
	return p
}

func (b *trafficSite) agent(panel, code string, extra ...string) func(syscall.Signal) {
	env := []string{"ZFRP_AGENT_DIR=" + b.agentDir, "ZFRP_PANEL_URL=" + panel, "ZFRP_ALLOW_INSECURE=true", "ZFRP_ENROLL_CODE=" + code}
	return b.spawn("agent", append(env, extra...)...)
}

func (b *trafficSite) call(method, path string, payload trafficJSON, status int) trafficJSON {
	b.t.Helper()
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			b.t.Fatal(err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(b.t.Context(), method, b.base+"/api/v1"+path, body)
	if err != nil {
		b.t.Fatal(err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.client.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != status {
		b.t.Fatalf("%s %s: got %d, want %d: %s (%v)", method, path, resp.StatusCode, status, raw, err)
	}
	var out trafficJSON
	if len(raw) != 0 || status != http.StatusAccepted {
		if err := json.Unmarshal(raw, &out); err != nil {
			b.t.Fatalf("%s %s: invalid JSON: %v", method, path, err)
		}
	}
	return out
}

func (b *trafficSite) online(id string) bool {
	return b.call("GET", "/nodes/"+id, nil, 200)["online"] == true
}

func (b *trafficSite) tunnel(nodeID, kind string, local, remote int) (string, string) {
	b.t.Helper()
	s := trafficJSON{"node_id": nodeID, "name": "s3-" + kind, "public_host": "127.0.0.1", "bind_addr": "127.0.0.1", "bind_port": frptest.Port(b.t)}
	if kind == "http" {
		s["vhost_http_port"] = remote
	}
	server := b.call("POST", "/frps", s, 201)["id"].(string)
	client := b.call("POST", "/frpc", trafficJSON{"node_id": nodeID, "frps_id": server}, 201)["id"].(string)
	proxy := trafficJSON{"frpc_id": client, "name": "s3-" + kind, "type": kind, "local_ip": "127.0.0.1", "local_port": local}
	if kind == "http" {
		proxy["custom_domains"] = []string{"stats.test"}
	} else {
		proxy["remote_port"] = remote
	}
	id := b.call("POST", "/tunnels", proxy, 201)["id"].(string)
	awaitTraffic(b.t, "隧道运行 "+kind, func() bool { return b.call("GET", "/tunnels/"+id, nil, 200)["status"] == "running" })
	return server, id
}

func (b *trafficSite) waitPort(p int) {
	awaitTraffic(b.t, "端口恢复", func() bool {
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", p), time.Second)
		if err != nil {
			return false
		}
		c.Close()
		return true
	})
}

func (b *trafficSite) sql(db *store.DB, q string) {
	b.t.Helper()
	if _, err := db.ExecContext(b.t.Context(), q); err != nil {
		b.t.Fatal(err)
	}
}

func (b *trafficSite) queued(proxy string, in int64) string {
	raw, err := os.ReadFile(filepath.Join(b.agentDir, "streams.json"))
	if err != nil {
		return ""
	}
	var q queueStateForBinaryTest
	if json.Unmarshal(raw, &q) != nil {
		return ""
	}
	for _, item := range q.Pending {
		for _, p := range item.Batch.Proxies {
			if p.Name == proxy && p.TodayIn == in {
				return item.ID
			}
		}
	}
	return ""
}

type queueStateForBinaryTest struct {
	Pending []struct {
		ID    string              `json:"id"`
		Batch protocol.StatsBatch `json:"batch"`
	} `json:"pending"`
}

func (b *trafficSite) total(server, proxy string) Traffic {
	q := url.Values{"frps_id": {server}, "tunnel_id": {proxy}, "from": {time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)}, "to": {time.Now().Add(time.Minute).UTC().Format(time.RFC3339)}}
	v := b.call("GET", "/stats/traffic?"+q.Encode(), nil, 200)["total"].(map[string]any)
	return Traffic{int64(v["bytes_in"].(float64)), int64(v["bytes_out"].(float64))}
}

func (b *trafficSite) awaitTotal(server, proxy string, want Traffic) {
	b.t.Helper()
	var got Traffic
	awaitTraffic(b.t, fmt.Sprintf("%s/%s 累计 %+v", server, proxy, want), func() bool {
		got = b.total(server, proxy)
		if got.BytesIn > want.BytesIn || got.BytesOut > want.BytesOut {
			b.t.Fatalf("累计超过预期: got %+v want %+v", got, want)
		}
		return got == want
	})
}

func awaitTraffic(t *testing.T, what string, f func() bool) {
	t.Helper()
	for deadline := time.Now().Add(95 * time.Second); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("等待超时：%s", what)
}

var testTrafficPayload = bytes.Repeat([]byte("zfrp-test"), 8192)

const tcpReplyBytes = 48 << 10

func trafficTCPBackend(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(15 * time.Second))
			p := make([]byte, len(testTrafficPayload))
			if _, err := io.ReadFull(c, p); err != nil {
				return
			}
			_, _ = c.Write(bytes.ToUpper(p[:tcpReplyBytes]))
			_, _ = io.Copy(io.Discard, c)
		}()
	}
}

func trafficTCPExchange(t *testing.T, port int) Traffic {
	t.Helper()
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 4*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	in, err := c.Write(testTrafficPayload)
	if err != nil {
		t.Fatal(err)
	}
	p := make([]byte, tcpReplyBytes)
	out, err := io.ReadFull(c, p)
	if err != nil || !bytes.Equal(p, bytes.ToUpper(testTrafficPayload[:tcpReplyBytes])) {
		t.Fatalf("TCP echo mismatch: %v", err)
	}
	return Traffic{int64(in), int64(out)}
}

type trafficReadCounter struct {
	r     io.Reader
	bytes int64
}

func (c *trafficReadCounter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.bytes += int64(n)
	return n, err
}

func trafficHTTPBackend(l net.Listener, wire chan<- Traffic) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		func() {
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(15 * time.Second))
			counter := &trafficReadCounter{r: c}
			req, err := http.ReadRequest(bufio.NewReader(counter))
			if err != nil {
				return
			}
			p, err := io.ReadAll(req.Body)
			req.Body.Close()
			if err != nil || !bytes.Equal(p, testTrafficPayload) {
				return
			}
			header := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", len(p))
			n, err := c.Write(append([]byte(header), bytes.ToUpper(p)...))
			if err != nil {
				return
			}
			select {
			case wire <- Traffic{counter.bytes, int64(n)}:
			default:
			}
		}()
	}
}

func trafficHTTPExchange(t *testing.T, port int, wire <-chan Traffic) Traffic {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	req, err := http.NewRequestWithContext(t.Context(), "POST", fmt.Sprintf("http://127.0.0.1:%d/", port), bytes.NewReader(testTrafficPayload))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "stats.test"
	r, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	p, err := io.ReadAll(r.Body)
	r.Body.Close()
	if r.StatusCode != 200 || err != nil || !bytes.Equal(p, bytes.ToUpper(testTrafficPayload)) {
		t.Fatalf("HTTP echo mismatch: %d %v", r.StatusCode, err)
	}
	select {
	case v := <-wire:
		return v
	case <-time.After(2 * time.Second):
		t.Fatal("no HTTP bytes at origin")
		return Traffic{}
	}
}

type trafficRelay struct {
	*httptest.Server
	mu              sync.Mutex
	blocked         bool
	active          map[*websocket.Conn]context.CancelFunc
	dropACK         atomic.Bool
	dropped, hellos atomic.Int64
	epochs          sync.Map
	acks            sync.Map
}

func newTrafficRelay(t *testing.T, base string) *trafficRelay {
	t.Helper()
	upstream, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	r := &trafficRelay{active: make(map[*websocket.Conn]context.CancelFunc)}
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, h *http.Request) {
		if h.URL.Path != "/api/v1/agent/ws" {
			proxy.ServeHTTP(w, h)
			return
		}
		r.mu.Lock()
		blocked := r.blocked
		r.mu.Unlock()
		if blocked {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		up, _, err := websocket.Dial(h.Context(), "ws"+strings.TrimPrefix(base, "http")+h.URL.Path, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": h.Header.Values("Authorization")}})
		if err != nil {
			http.Error(w, "panel unavailable", http.StatusBadGateway)
			return
		}
		defer up.CloseNow()
		down, err := websocket.Accept(w, h, nil)
		if err != nil {
			return
		}
		defer down.CloseNow()
		up.SetReadLimit(protocol.MaxMessageBytes)
		down.SetReadLimit(protocol.MaxMessageBytes)
		ctx, cancel := context.WithCancel(h.Context())
		defer cancel()
		r.mu.Lock()
		if r.blocked {
			r.mu.Unlock()
			return
		}
		r.active[down] = cancel
		r.mu.Unlock()
		defer func() { r.mu.Lock(); delete(r.active, down); r.mu.Unlock() }()
		var stats sync.Map
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer cancel()
			for {
				kind, data, err := up.Read(ctx)
				if err != nil {
					return
				}
				var e protocol.Envelope
				if json.Unmarshal(data, &e) == nil {
					if _, ok := stats.Load(e.ReplyTo); ok {
						if e.Type == protocol.TypeAck {
							if r.dropACK.Load() {
								r.dropped.Add(1)
								continue
							}
							r.acks.Store(e.ReplyTo, true)
						}
						stats.Delete(e.ReplyTo)
					}
				}
				if down.Write(ctx, kind, data) != nil {
					return
				}
			}
		}()
		for {
			kind, data, err := down.Read(ctx)
			if err != nil {
				break
			}
			var e protocol.Envelope
			if json.Unmarshal(data, &e) == nil {
				switch e.Type {
				case protocol.TypeHello:
					r.hellos.Add(1)
					if h, err := protocol.Decode[protocol.Hello](e); err == nil {
						r.report(h.Instances)
					}
				case protocol.TypeInstanceStatus:
					if status, err := protocol.Decode[protocol.InstanceStatus](e); err == nil {
						r.report(status.Instances)
					}
				}
				if e.Type == protocol.TypeStatsBatch {
					stats.Store(e.ID, true)
				}
			}
			if up.Write(ctx, kind, data) != nil {
				break
			}
		}
		cancel()
		<-done
	}))
	t.Cleanup(func() { r.offline(true); r.Server.Close() })
	return r
}

func (r *trafficRelay) offline(block bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blocked = block
	if block {
		for _, cancel := range r.active {
			cancel()
		}
	}
}

func (r *trafficRelay) report(reports []protocol.InstanceReport) {
	for _, i := range reports {
		if i.Epoch != "" {
			r.epochs.Store(i.InstanceID, i.Epoch)
		}
	}
}

func (r *trafficRelay) epoch(id string) string {
	v, _ := r.epochs.Load(id)
	e, _ := v.(string)
	return e
}
