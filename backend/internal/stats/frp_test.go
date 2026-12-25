package stats

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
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
	echoErr := make(chan error, 1)
	go func() {
		conn, err := echo.Accept()
		if err != nil {
			echoErr <- err
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		v := make([]byte, requestSize)
		if _, err = io.ReadFull(conn, v); err == nil && !bytes.Equal(v, payload) {
			err = fmt.Errorf("目标服务收到的请求内容错误")
		}
		if err == nil {
			_, err = io.Copy(conn, bytes.NewReader(response))
		}
		echoErr <- err
	}()
	bind, web, proxy := listener(t), listener(t), listener(t)
	bp, wp, pp := port(bind), port(web), port(proxy)
	_ = bind.Close()
	_ = web.Close()
	_ = proxy.Close()
	const user = "test-user"
	const password = "test-password"
	startFRP(t, bins["frps"], map[string]any{"bindAddr": "127.0.0.1", "bindPort": bp, "proxyBindAddr": "127.0.0.1",
		"webServer": map[string]any{"addr": "127.0.0.1", "port": wp, "user": user, "password": password}})
	startFRP(t, bins["frpc"], map[string]any{"serverAddr": "127.0.0.1", "serverPort": bp, "loginFailExit": false,
		"proxies": []any{map[string]any{"name": "t1", "type": "tcp", "localIP": "127.0.0.1", "localPort": port(echo), "remotePort": pp}}})
	q, err := collector.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := collector.Collector{Source: fixedTargets{{InstanceID: "s1", Epoch: "official-run", Address: fmt.Sprintf("127.0.0.1:%d", wp), User: user, Password: password, Location: time.UTC}}, Queue: q}
	m.Streams = gateFunc(func(_ context.Context, n, i, s string, f func() error) error {
		if n != "server" || i != "s1" || q.Streams()[i].ID != s {
			return fmt.Errorf("unbound test stream")
		}
		return f()
	})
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
	deadline := time.Now().Add(20 * time.Second)
	for {
		err := poll()
		if err == nil {
			if v, ok := total(); ok {
				if v != (Traffic{}) {
					t.Fatalf("nonzero baseline: %+v", v)
				}
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("frpc TCP 代理未就绪: %v", err)
		}
		time.Sleep(150 * time.Millisecond)
	}
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", pp), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.Copy(conn, bytes.NewReader(payload)); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(conn)
	if err != nil || !bytes.Equal(got, response) {
		t.Fatalf("通过 frp 收到 %d 字节: %v", len(got), err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-echoErr; err != nil {
		t.Fatal(err)
	}
	const cycle = 3 * time.Second
	time.Sleep(cycle) // The first sample after one configured sampling interval.
	if err := poll(); err != nil {
		t.Fatal(err)
	}
	v, ok := total()
	if !ok || v != (Traffic{requestSize, responseSize}) {
		t.Fatalf("传输一个采样周期后得到 %+v，需要 in=%d out=%d", v, requestSize, responseSize)
	}
	if err := poll(); err != nil {
		t.Fatal(err)
	}
	if more, _ := total(); more != v {
		t.Fatalf("无额外传输但累计变化: %+v → %+v", v, more)
	}
	t.Logf("frp v0.72.1 实传 in=%d out=%d，%s 后第一个样本误差 0 字节", v.BytesIn, v.BytesOut, cycle)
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

func startFRP(t *testing.T, bin string, config any) {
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
	cmd.Env = append(os.Environ(), "TZ=UTC")
	cmd.Stdout = f
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		f.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = f.Close()
		if t.Failed() {
			if log, err := os.ReadFile(f.Name()); err == nil {
				t.Logf("%s: %s", filepath.Base(bin), log)
			}
		}
	})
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
