package stats

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/collector"
)

type fixedTargets []collector.Target

func (s fixedTargets) FrpsTargets(context.Context) ([]collector.Target, error) { return s, nil }

// This exercises unmodified upstream binaries and the actual dashboard,
// durable queue and SQLite accumulator, not a simulated counter response.
func TestOfficialFRPTraffic(t *testing.T) {
	if testing.Short() {
		t.Skip("需要下载并运行官方 frp")
	}
	bins := officialFRP(t)
	m, _ := testModule(t, "UTC")
	const requestSize = 64 << 10
	const responseSize = 96 << 10
	payload := bytes.Repeat([]byte{0x5a}, requestSize)
	response := bytes.Repeat([]byte{0xa5}, responseSize)
	echo := listener(t)
	go func() {
		for {
			conn, err := echo.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
				v := make([]byte, requestSize)
				if _, err := io.ReadFull(conn, v); err != nil || !bytes.Equal(v, payload) {
					return
				}
				if _, err := io.Copy(conn, bytes.NewReader(response)); err != nil {
					return
				}
				// Hold the TCP work connection open after both payloads are received.
				_, _ = io.Copy(io.Discard, conn)
			}()
		}
	}()
	bind, web, proxy := listener(t), listener(t), listener(t)
	bp, wp, pp := port(bind), port(web), port(proxy)
	_ = bind.Close()
	_ = web.Close()
	_ = proxy.Close()
	const user = "test-user"
	const password = "test-password"
	// A per-process fixed-offset TZif crosses midnight during this test,
	// without modifying the server's timezone or system clock.
	rollover := time.Now().UTC().Truncate(time.Second).Add(15 * time.Second)
	zoneFile, zone := testFRPZone(t, rollover)
	serverCfg := map[string]any{"bindAddr": "127.0.0.1", "bindPort": bp, "proxyBindAddr": "127.0.0.1",
		"webServer": map[string]any{"addr": "127.0.0.1", "port": wp, "user": user, "password": password}}
	stopServer := startFRP(t, bins["frps"], serverCfg, zoneFile)
	startFRP(t, bins["frpc"], map[string]any{"serverAddr": "127.0.0.1", "serverPort": bp, "loginFailExit": false,
		"proxies": []any{map[string]any{"name": "t1", "type": "tcp", "localIP": "127.0.0.1", "localPort": port(echo), "remotePort": pp}}}, "UTC")

	q, err := collector.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	targets := fixedTargets{{InstanceID: "s1", Epoch: "official-run", Address: fmt.Sprintf("127.0.0.1:%d", wp), User: user, Password: password, Location: zone}}
	c := collector.Collector{Source: targets, Queue: q}
	poll := func() error {
		if err := c.Poll(t.Context()); err != nil {
			return err
		}
		ready, err := q.Ready(map[string]string{"s1": q.Streams()["s1"].ID})
		if err != nil {
			return err
		}
		for _, e := range ready {
			if err := m.handleBatch(t.Context(), "server", e); err != nil {
				return err
			}
			if err := q.Confirm(e.ID); err != nil {
				return err
			}
		}
		return nil
	}
	from := time.Now().UTC().Add(-time.Hour)
	total := func() (Traffic, bool) {
		v, ok, err := m.TotalMeasured(t.Context(), Scope{TunnelID: "t1"}, from, time.Now().UTC().Add(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		return v, ok
	}
	await := func(what string, condition func() bool) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			err := poll()
			if err == nil && condition() {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %v", what, err)
			}
			time.Sleep(150 * time.Millisecond)
		}
	}
	assertTotal := func(mult int64) {
		t.Helper()
		v, ok := total()
		if !ok || v != (Traffic{mult * requestSize, mult * responseSize}) {
			t.Fatalf("traffic %+v measured=%v want multiplier %d", v, ok, mult)
		}
	}
	transfer := func() net.Conn {
		t.Helper()
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", pp), 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := io.Copy(conn, bytes.NewReader(payload)); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, responseSize)
		if _, err := io.ReadFull(conn, got); err != nil || !bytes.Equal(got, response) {
			t.Fatalf("通过 frp 收到错误内容: %v", err)
		}
		return conn
	}
	cursorIs := func(epoch, day string, in, out int64) bool {
		var gotEpoch, gotDay string
		var gotIn, gotOut int64
		var present bool
		err := m.DB.QueryRowContext(t.Context(), `SELECT epoch,server_day,last_in,last_out,present FROM traffic_cursors WHERE frps_id='s1' AND proxy_name='t1'`).Scan(&gotEpoch, &gotDay, &gotIn, &gotOut, &present)
		return err == nil && present && gotEpoch == epoch && gotDay == day && gotIn == in && gotOut == out
	}
	oldDay := rollover.Add(-time.Second).In(zone).Format(time.DateOnly)
	newDay := rollover.In(zone).Format(time.DateOnly)
	await("frpc TCP 代理未就绪", func() bool { return cursorIs("official-run", oldDay, 0, 0) })
	conn := transfer()
	if err := poll(); err != nil {
		t.Fatal(err)
	}
	assertTotal(0) // Live bytes are invisible until frps's TCP copy closes.
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	const cycle = 3 * time.Second
	time.Sleep(cycle)
	if err := poll(); err != nil {
		t.Fatal(err)
	}
	assertTotal(1)
	if !cursorIs("official-run", oldDay, requestSize, responseSize) {
		t.Fatal("first transfer did not complete before frps local midnight")
	}
	if sleep := time.Until(rollover) + 100*time.Millisecond; sleep > 0 {
		time.Sleep(sleep)
	}
	await("跨午夜后 frps 当日计数未归零", func() bool { return cursorIs("official-run", newDay, 0, 0) })
	assertTotal(1)
	_ = transfer().Close()
	await("跨午夜后第二笔传输未计入", func() bool { return cursorIs("official-run", newDay, requestSize, responseSize) })
	assertTotal(2)
	unclosed := transfer()
	if err := poll(); err != nil {
		t.Fatal(err)
	}
	assertTotal(2)
	stopServer() // SIGKILL: frps never accounts for the still-open connection.
	_ = unclosed.Close()
	targets[0].Epoch = "official-restart"
	startFRP(t, bins["frps"], serverCfg, zoneFile)
	await("frps 重启后代理未恢复或计数未归零", func() bool { return cursorIs("official-restart", newDay, 0, 0) })
	assertTotal(2)
	_ = transfer().Close()
	await("重启后的真实流量未计入", func() bool { return cursorIs("official-restart", newDay, requestSize, responseSize) })
	assertTotal(3)
	t.Logf("官方 frp v0.72.1：长连接关闭后一个 %s 周期内误差 0 B，实际跨日和进程重启回归通过", cycle)
}

func testFRPZone(t *testing.T, rollover time.Time) (string, *time.Location) {
	t.Helper()
	offset := int((86400 - rollover.Unix()%86400) % 86400)
	if offset > 43200 {
		offset -= 86400
	}
	raw := make([]byte, 54)
	copy(raw, "TZif")
	binary.BigEndian.PutUint32(raw[36:40], 1)
	binary.BigEndian.PutUint32(raw[40:44], 4)
	binary.BigEndian.PutUint32(raw[44:48], uint32(int32(offset)))
	copy(raw[50:], "TST\x00")
	file := filepath.Join(t.TempDir(), "tzif")
	if err := os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return file, time.FixedZone("TST", offset)
}

func listener(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}
func port(l net.Listener) int { return l.Addr().(*net.TCPAddr).Port }

func startFRP(t *testing.T, bin string, config any, tz string) func() {
	t.Helper()
	dir := t.TempDir()
	file := filepath.Join(dir, "config.json")
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dir, "frp.log"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), bin, "-c", file)
	cmd.Env = append(os.Environ(), "TZ="+tz)
	cmd.Stdout = f
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		f.Close()
		t.Fatal(err)
	}
	var once sync.Once
	stop := func() { once.Do(func() { _ = cmd.Process.Kill(); _ = cmd.Wait(); _ = f.Close() }) }
	t.Cleanup(func() {
		stop()
		if t.Failed() {
			if log, err := os.ReadFile(f.Name()); err == nil {
				t.Logf("%s: %s", filepath.Base(bin), log)
			}
		}
	})
	return stop
}

func officialFRP(t *testing.T) map[string]string {
	t.Helper()
	sums := map[string]string{
		"amd64": "2cd1ea94ad059d457d52a74a5346fa7807ed196187405e834f5547df20ee4394",
		"arm64": "3e871c34999cc25a20078fe3ccd3e58c6bdd339abe7a07320c5431cb08f0ce2d",
	}
	want, ok := sums[runtime.GOARCH]
	if runtime.GOOS != "linux" || !ok {
		t.Skip("官方 frp 集成测试目前仅支持 Linux amd64/arm64")
	}
	asset := "frp_0.72.1_linux_" + runtime.GOARCH
	client := &http.Client{Timeout: 90 * time.Second}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://github.com/fatedier/frp/releases/download/v0.72.1/"+asset+".tar.gz", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("下载官方 frp: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("下载官方 frp: HTTP %s, %v", resp.Status, err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(raw)); got != want {
		t.Fatalf("官方 frp SHA256 不匹配: %s", got)
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	out := map[string]string{}
	dir := t.TempDir()
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		name := strings.TrimPrefix(h.Name, asset+"/")
		if h.Typeflag != tar.TypeReg || !(name == "frps" || name == "frpc") || h.Name != path.Join(asset, name) {
			continue
		}
		p := filepath.Join(dir, name)
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
		if err != nil {
			t.Fatal(err)
		}
		n, err := io.Copy(f, tr)
		closeErr := f.Close()
		if err != nil || closeErr != nil || n != h.Size {
			t.Fatalf("提取 %s: %d/%d, %v/%v", name, n, h.Size, err, closeErr)
		}
		out[name] = p
	}
	if len(out) != 2 {
		t.Fatalf("官方归档缺少程序: %v", out)
	}
	return out
}
