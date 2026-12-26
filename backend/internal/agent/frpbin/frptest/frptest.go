// Package frptest 为测试提供官方 frp 程序：从官方地址下载一次并缓存，核对校验值后在本地提供。
package frptest

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/version"
)

// Asset 返回官方基准版本，URL 指向本地服务。-short 时跳过测试；下载失败则测试失败，不会静默通过。
func Asset(t testing.TB) protocol.Asset {
	t.Helper()
	if testing.Short() {
		t.Skip("需要官方 frp 程序")
	}
	a, ok := frpbin.Baseline(version.BaselineFRP, runtime.GOOS, runtime.GOARCH)
	if !ok {
		t.Skipf("没有 %s/%s 的基准版本", runtime.GOOS, runtime.GOARCH)
	}
	return ServeOfficial(t, a)
}

// ServeOfficial 校验测试指定的官方安装包，另以回环 URL 提供给 agent。
func ServeOfficial(t testing.TB, a protocol.Asset) protocol.Asset {
	t.Helper()
	file, err := cached(a)
	if err != nil {
		t.Fatalf("获取官方 frp: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, file) }))
	t.Cleanup(srv.Close)
	a.URL = srv.URL + "/" + a.FileName
	return a
}

func cached(a protocol.Asset) (string, error) {
	dir := os.Getenv("GOCACHE") // 测试容器会保留此目录
	if dir == "" {
		var err error
		if dir, err = os.UserCacheDir(); err != nil {
			return "", err
		}
	}
	dir = filepath.Join(filepath.Dir(dir), "zfrp-frptest")
	file := filepath.Join(dir, a.FileName)
	if raw, err := os.ReadFile(file); err == nil && sum(raw) == a.SHA256 {
		return file, nil
	}
	client := &http.Client{Timeout: 3 * time.Minute}
	resp, err := client.Get(a.URL)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK || sum(raw) != a.SHA256 {
		return "", errors.New("下载内容与官方校验值不符: " + resp.Status)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, "download-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(raw)
	if err := errors.Join(err, tmp.Close()); err != nil {
		return "", err
	}
	return file, os.Rename(tmp.Name(), file)
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

var nextPort atomic.Int64

func init() { nextPort.Store(rand.Int64N(20000)) }

// Port 返回一个当前空闲的 TCP 端口。取自临时端口范围之外，不会被并行测试的对外连接占用；
// 从随机位置起依次分配，同一进程中的并行测试不会得到相同的端口。
func Port(t testing.TB) int {
	t.Helper()
	for range 100 {
		p := 10000 + int(nextPort.Add(1)%20000)
		if l, err := net.ListenTCP("tcp", &net.TCPAddr{Port: p}); err == nil {
			l.Close()
			return p
		}
	}
	t.Fatal("找不到空闲端口")
	return 0
}

// Echo 启动一个本地服务，对每个连接返回 name，用于确认隧道通到了哪里。
func Echo(t testing.TB, name string) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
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
				io.WriteString(c, name+"\n")
				// 等对方读完再关闭：KCP 会丢弃关闭时尚未送达的数据。
				c.SetDeadline(time.Now().Add(5 * time.Second))
				c.Read(make([]byte, 1))
			}()
		}
	}()
	return l.Addr().(*net.TCPAddr).Port
}

// Read 连接本地端口并读取一行，连不上时返回空。
func Read(port int) string {
	c, err := net.DialTimeout("tcp", (&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}).String(), time.Second)
	if err != nil {
		return ""
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(2 * time.Second))
	line, _ := bufio.NewReader(c).ReadString('\n')
	return strings.TrimSuffix(line, "\n")
}

// Eventually 等待条件成立。
func Eventually(t testing.TB, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("等待超时：%s", what)
}
