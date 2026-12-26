package instance_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin"
	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin/frptest"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/frpc"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

// In the isolated Linux test container, build the release entry point:
// go build -o /tmp/zfrp-s2 ./cmd/zfrp
// ZFRP_E2E_BINARY=/tmp/zfrp-s2 go test -count=1 -run '^TestE2ES2TunnelBinaries$' ./internal/instance
func TestE2ES2TunnelBinaries(t *testing.T) {
	bin := os.Getenv("ZFRP_E2E_BINARY")
	if bin == "" {
		t.Skip("设置 ZFRP_E2E_BINARY 运行隧道流量测试")
	}
	if runtime.GOOS != "linux" {
		t.Fatal("隧道流量测试需要 Linux（读取 agent 的子进程 PID）")
	}
	b := &binarySite{t: t, bin: bin, addr: loopback(frptest.Port(t)), setup: rand.Text(), panelDir: t.TempDir(), serverDir: t.TempDir(), clientDir: t.TempDir()}
	otherDir := t.TempDir()
	// Share the official archive cache, not the agents’ own version stores.
	asset := frptest.Asset(t)
	for _, dir := range []string{b.serverDir, b.clientDir, otherDir} {
		versions, err := frpbin.New(filepath.Join(dir, "versions"), nil)
		if err != nil {
			t.Fatal(err)
		}
		if e := versions.Ensure(t.Context(), asset, nil); e != nil {
			t.Fatal(e)
		}
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	b.http = &http.Client{Jar: jar, Timeout: 3 * time.Second}
	panel := b.panel()
	b.call("POST", "/auth/setup", obj{"setup_token": b.setup, "username": "s2-test", "password": rand.Text()}, 201)
	panelURL := "http://" + b.addr
	relay := newBinaryRelay(t, panelURL)
	b.agent(b.serverDir, panelURL, b.code(obj{"node_name": "s2-frps", "role": "frps"}))
	a := b.agent(b.clientDir, relay.URL, b.code(obj{"node_name": "s2-a", "role": "frpc"}))
	other := b.agent(otherDir, panelURL, b.code(obj{"node_name": "s2-b", "role": "frpc"}))
	serverNode, nodeA, nodeB := b.online(b.serverDir), b.online(b.clientDir), b.online(otherDir)
	if nodeA == nodeB {
		t.Fatal("两台 frpc 设备应有不同的身份")
	}
	vhost := frptest.Port(t)
	server := b.call("POST", "/frps", obj{"node_id": serverNode, "name": "s2-frps", "public_host": "127.0.0.1", "bind_addr": "127.0.0.1", "bind_port": frptest.Port(t), "vhost_http_port": vhost, "frp_version": "0.72.1", "options": obj{"proxy_bind_addr": "127.0.0.1"}}, 201)["id"].(string)
	addClient := func(node string) string {
		return b.call("POST", "/frpc", obj{"node_id": node, "frps_id": server, "frp_version": "0.72.1"}, 201)["id"].(string)
	}
	clientA, clientB := addClient(nodeA), addClient(nodeB)
	for _, id := range []string{server, clientA, clientB} {
		b.synced(id)
		if got := b.call("GET", "/instances/"+id, nil, 200)["version"]; got != "0.72.1" {
			t.Fatalf("实例 %s 使用版本 %v，期望 0.72.1", id, got)
		}
	}

	addTunnel := func(client, typ, name string, port int, extra obj) string {
		p := obj{"frpc_id": client, "type": typ, "name": name, "local_ip": "127.0.0.1", "local_port": port}
		for k, v := range extra {
			p[k] = v
		}
		return b.call("POST", "/tunnels", p, 201)["id"].(string)
	}
	tcpPort, newPort, otherPort, visitorPort := frptest.Port(t), frptest.Port(t), frptest.Port(t), frptest.Port(t)
	tcpA := addTunnel(clientA, "tcp", "tcp-a", tcpEcho(t, "tcp-a"), obj{"remote_port": tcpPort})
	tcpB := addTunnel(clientB, "tcp", "tcp-b", tcpEcho(t, "tcp-b"), obj{"remote_port": otherPort})
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "http-a:")
		_, _ = io.Copy(w, r.Body)
	}))
	t.Cleanup(web.Close)
	webPort := web.Listener.Addr().(*net.TCPAddr).Port
	oldHost, newHost := "old.s2.example.test", "new.s2.example.test"
	httpID := addTunnel(clientA, "http", "http-a", webPort, obj{"custom_domains": []string{oldHost}})
	stcp := addTunnel(clientA, "stcp", "stcp-a", tcpEcho(t, "stcp-a"), nil)
	visitor := b.call("POST", "/visitors", obj{"frpc_id": clientA, "tunnel_id": stcp, "name": "stcp-visitor", "bind_addr": "127.0.0.1", "bind_port": visitorPort}, 201)["id"].(string)
	udpLocal, udpPort := udpEcho(t), freeUDP(t)
	udp := addTunnel(clientB, "udp", "udp-b", udpLocal, obj{"remote_port": udpPort})
	b.synced(clientA)
	b.synced(clientB)

	waitTCP(t, tcpPort, "tcp-a")
	waitHTTP(t, vhost, oldHost, true)
	frptest.Eventually(t, "UDP 双向流量", func() bool { return udpTraffic(udpPort) })
	stcpConn := holdTCP(t, visitorPort, "stcp-a")
	otherConn := holdTCP(t, otherPort, "tcp-b")
	pidB := waitFrpcPID(t, other, otherDir, clientB)
	assertOther := func() {
		t.Helper()
		assertPID(t, other, otherDir, clientB, pidB)
		assertStream(t, otherConn, "tcp-b")
	}

	// Frpc reloads its on-disk configuration after being killed with no panel available.
	oldPID := waitFrpcPID(t, a, b.clientDir, clientA)
	panel.stop(syscall.SIGTERM)
	a.stop(syscall.SIGKILL)
	stcpConn.Close()
	waitTCPClosed(t, tcpPort)
	a = b.agent(b.clientDir, relay.URL, "")
	waitTCP(t, tcpPort, "tcp-a")
	waitHTTP(t, vhost, oldHost, true)
	stcpConn = holdTCP(t, visitorPort, "stcp-a")
	pidA := waitFrpcPID(t, a, b.clientDir, clientA)
	if pidA == oldPID {
		t.Fatal("SIGKILL 后应该由 agent 重启 frpc，而不是沿用旧进程")
	}
	assertOther()
	panel = b.panel()
	b.waitOnline(nodeA, true)
	b.waitOnline(nodeB, true)
	b.synced(clientA)
	t.Log("面板停机期间 SIGKILL 并重启设备 A 的 agent，TCP、HTTP 和 STCP 流量在面板重启前恢复，设备 B 原连接持续可用")

	assertUnchanged := func() {
		t.Helper()
		assertPID(t, a, b.clientDir, clientA, pidA)
		assertStream(t, stcpConn, "stcp-a")
		assertOther()
	}
	for _, item := range []struct {
		id     string
		change obj
		up     func()
		down   func()
		old    func()
	}{
		{tcpA, obj{"remote_port": newPort}, func() { waitTCP(t, newPort, "tcp-a") }, func() { waitTCPClosed(t, newPort) }, func() { waitTCPClosed(t, tcpPort) }},
		{httpID, obj{"custom_domains": []string{newHost}}, func() { waitHTTP(t, vhost, newHost, true) }, func() { waitHTTP(t, vhost, newHost, false) }, func() { waitHTTP(t, vhost, oldHost, false) }},
	} {
		path := "/tunnels/" + item.id
		b.call("PATCH", path, item.change, 200)
		b.synced(clientA)
		item.up()
		item.old()
		assertUnchanged()
		b.call("PATCH", path, obj{"enabled": false}, 200)
		b.synced(clientA)
		item.down()
		assertUnchanged()
		b.call("PATCH", path, obj{"enabled": true}, 200)
		b.synced(clientA)
		item.up()
		assertUnchanged()
		b.call("DELETE", path, nil, 204)
		b.synced(clientA)
		item.down()
		b.call("GET", path, nil, 404)
		assertUnchanged()
	}
	t.Log("TCP 更换端口、HTTP 更换域名后新地址可收发、旧地址失效；停用、启用、删除均生效，frpc PID 和其他隧道的原 TCP 连接不变")

	stcpConn.Close()
	b.call("DELETE", "/visitors/"+visitor, nil, 204)
	b.synced(clientA)
	waitTCPClosed(t, visitorPort)
	b.call("DELETE", "/tunnels/"+stcp, nil, 204)
	b.synced(clientA)
	relay.block(true)
	b.waitOnline(nodeA, false)
	b.call("DELETE", "/frpc/"+clientA, nil, 202)
	if got := b.call("GET", "/instances/"+clientA, nil, 200)["deleting"]; got != true {
		t.Fatalf("离线 frpc 删除应等待设备确认：%v", got)
	}
	for _, enabled := range []bool{false, true} {
		out := b.call("POST", "/tunnels", obj{"frpc_id": clientA, "type": "tcp", "name": "不能新建", "local_ip": "127.0.0.1", "local_port": newPort, "remote_port": tcpPort, "enabled": enabled}, 409)
		if e := out["error"].(map[string]any)["code"]; e != "deleting" {
			t.Fatalf("frpc 删除中，新建隧道 enabled=%v 应触发 deleting，实际 %v", enabled, e)
		}
	}
	assertOther()
	relay.block(false)
	b.waitOnline(nodeA, true)
	frptest.Eventually(t, "设备重连后完成 frpc 删除", func() bool {
		return b.getStatus("/frpc/"+clientA) == 404 && b.absent(clientA)
	})
	assertOther()
	frptest.Eventually(t, "另一台设备的 UDP 仍可收发", func() bool { return udpTraffic(udpPort) })
	b.call("DELETE", "/tunnels/"+udp, nil, 204)
	b.call("DELETE", "/tunnels/"+tcpB, nil, 204)
	b.synced(clientB)
	waitTCPClosed(t, otherPort)
	t.Log("STCP 经访问端、UDP 均完成双向流量；设备 A 离线删除期间拒绝新建，重连后完成删除，设备 B 流量正常")
	panel.stop(syscall.SIGTERM)
}

func loopback(port int) string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) }

func tcpEcho(t *testing.T, prefix string) int {
	t.Helper()
	l, err := net.Listen("tcp", loopback(0))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				buf := make([]byte, 16)
				for {
					if _, err := io.ReadFull(c, buf); err != nil {
						return
					}
					if _, err := fmt.Fprintf(c, "%s:%s", prefix, buf); err != nil {
						return
					}
				}
			}()
		}
	}()
	return l.Addr().(*net.TCPAddr).Port
}

func exchange(c net.Conn, prefix string) error {
	payload := rand.Text()[:16]
	want := prefix + ":" + payload
	if err := c.SetDeadline(time.Now().Add(time.Second)); err != nil {
		return err
	}
	if _, err := io.WriteString(c, payload); err != nil {
		return err
	}
	buf := make([]byte, len(want))
	if _, err := io.ReadFull(c, buf); err != nil {
		return err
	}
	if string(buf) != want {
		return fmt.Errorf("返回 %q，期望 %q", buf, want)
	}
	return nil
}

func holdTCP(t *testing.T, port int, prefix string) net.Conn {
	t.Helper()
	var conn net.Conn
	frptest.Eventually(t, "TCP 双向流量 "+prefix, func() bool {
		c, err := net.DialTimeout("tcp", loopback(port), 400*time.Millisecond)
		if err != nil {
			return false
		}
		if exchange(c, prefix) != nil {
			c.Close()
			return false
		}
		conn = c
		return true
	})
	t.Cleanup(func() { conn.Close() })
	return conn
}

func waitTCP(t *testing.T, port int, prefix string) { holdTCP(t, port, prefix).Close() }

func waitTCPClosed(t *testing.T, port int) {
	t.Helper()
	frptest.Eventually(t, fmt.Sprintf("端口 %d 不再监听", port), func() bool {
		c, err := net.DialTimeout("tcp", loopback(port), 400*time.Millisecond)
		if c != nil {
			c.Close()
		}
		return errors.Is(err, syscall.ECONNREFUSED)
	})
}

func assertStream(t *testing.T, c net.Conn, prefix string) {
	t.Helper()
	if err := exchange(c, prefix); err != nil {
		t.Fatalf("%s 原连接没有保持：%v", prefix, err)
	}
}

func waitHTTP(t *testing.T, port int, host string, up bool) {
	t.Helper()
	transport := &http.Transport{DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: time.Second}
	frptest.Eventually(t, fmt.Sprintf("HTTP 域名 %s 可用=%v", host, up), func() bool {
		payload := rand.Text()
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+loopback(port)+"/s2", strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		r.Host = host
		resp, err := client.Do(r)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if !up {
			return err == nil && resp.StatusCode == http.StatusNotFound
		}
		return err == nil && resp.StatusCode == http.StatusOK && string(raw) == "http-a:"+payload
	})
}

func udpEcho(t *testing.T) int {
	t.Helper()
	l, err := net.ListenPacket("udp4", loopback(0))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		buf := make([]byte, 512)
		for {
			n, from, err := l.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = l.WriteTo(append([]byte("udp-b:"), buf[:n]...), from)
		}
	}()
	return l.LocalAddr().(*net.UDPAddr).Port
}

func freeUDP(t *testing.T) int {
	t.Helper()
	l, err := net.ListenPacket("udp4", loopback(0))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.LocalAddr().(*net.UDPAddr).Port
}

func udpTraffic(port int) bool {
	c, err := net.DialTimeout("udp4", loopback(port), time.Second)
	if err != nil {
		return false
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(time.Second))
	payload := rand.Text()
	if _, err := io.WriteString(c, payload); err != nil {
		return false
	}
	var buf [512]byte
	n, err := c.Read(buf[:])
	return err == nil && string(buf[:n]) == "udp-b:"+payload
}

func waitFrpcPID(t *testing.T, agent *binaryProcess, dir, id string) string {
	t.Helper()
	var pid string
	frptest.Eventually(t, "真实 frpc 子进程 "+id, func() bool { pid = frpcPID(agent, dir, id); return pid != "" })
	return pid
}

func assertPID(t *testing.T, agent *binaryProcess, dir, id, want string) {
	t.Helper()
	if got := frpcPID(agent, dir, id); got != want {
		t.Fatalf("只改隧道不应重启 frpc %s：PID %q → %q", id, want, got)
	}
}

func frpcPID(agent *binaryProcess, dir, id string) string {
	config := filepath.Join(dir, "instances", id, "current", "config.json")
	files, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/children", agent.cmd.Process.Pid))
	for _, path := range files {
		children, _ := os.ReadFile(path)
		for _, pid := range strings.Fields(string(children)) {
			args, _ := os.ReadFile(filepath.Join("/proc", pid, "cmdline"))
			argv := bytes.Split(args, []byte{0})
			if len(argv) == 4 && filepath.Base(string(argv[0])) == "frpc" && string(argv[1]) == "-c" && string(argv[2]) == config {
				return pid
			}
		}
	}
	return ""
}

type unavailableProxySource struct{ err error }

func (s unavailableProxySource) ProxiesFor(context.Context, store.Querier, string) (frpc.Proxies, error) {
	return frpc.Proxies{}, s.err
}

func TestFRPCRenderRejectsUnimplementedProxySource(t *testing.T) {
	p := newPanel(t, nil)
	s := p.gw.add("s2-render-s", "frps")
	c := p.gw.add("s2-render-c", "frpc")
	server := p.call("POST", "/frps", obj{"node_id": s, "name": "s2-render", "public_host": "127.0.0.1", "bind_port": 7000}, 201)["id"].(string)
	client := p.call("POST", "/frpc", obj{"node_id": c, "frps_id": server}, 201)["id"].(string)
	m := &frpc.Module{Deps: frpc.Deps{Instances: p.inst, Servers: p.servers}}
	unavailable := apierr.NotImplemented("test.proxies")
	m.RegisterProxies(unavailableProxySource{err: unavailable})
	if got, err := m.Render(t.Context(), p.db, client); !errors.Is(err, unavailable) || got != (instance.Rendered{}) {
		t.Fatalf("Render 应传播隧道来源的 501，不得生成清空隧道的配置：渲染结果非空=%v，错误=%v", got != (instance.Rendered{}), err)
	}
	m.RegisterProxies(unavailableProxySource{})
	if got, err := m.Render(t.Context(), p.db, client); err != nil || got.Config == "" {
		t.Fatalf("正常的空隧道列表仍应生成配置：%v", err)
	}
}
