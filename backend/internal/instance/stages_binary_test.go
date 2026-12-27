package instance_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin/frptest"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

func TestE2EApplyStagesAndAgentLock(t *testing.T) {
	for _, mode := range []string{"failure", "queued_then_restart", "queued_without_restart"} {
		t.Run(mode, func(t *testing.T) { testApplyStagesAndAgentLock(t, mode) })
	}
}

func readApplyFixture(t *testing.T) (protocol.Asset, []byte) {
	t.Helper()
	asset := frptest.Asset(t)
	res, err := http.Get(asset.URL)
	if err != nil {
		t.Fatal(err)
	}
	archive, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("读取本地 frp 测试镜像: %v / %d", err, res.StatusCode)
	}
	return asset, archive
}

func testApplyStagesAndAgentLock(t *testing.T, mode string) {
	bin := os.Getenv("ZFRP_E2E_BINARY")
	if bin == "" {
		t.Skip("设置 ZFRP_E2E_BINARY 运行进程级联调")
	}
	asset, archive := readApplyFixture(t)
	var slowHits, goodHits atomic.Int32
	releaseSlow := make(chan struct{})
	var releaseOnce sync.Once
	goodStarted := make(chan struct{})
	newAttempts := make(chan int32, 8)
	oldRetried := make(chan struct{})
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/slow/"):
			if slowHits.Add(1) == 2 {
				close(oldRetried)
			}
			select {
			case <-releaseSlow:
				http.Error(w, "模拟下载失败", http.StatusServiceUnavailable)
			case <-r.Context().Done():
			}
		case strings.HasPrefix(r.URL.Path, "/good/"):
			attempt := goodHits.Add(1)
			if attempt == 1 {
				close(goodStarted)
			}
			if mode == "queued_then_restart" && attempt <= 2 {
				newAttempts <- attempt
				<-r.Context().Done() // allow two forced reconnects while the replacement is in flight
				return
			}
			if mode == "failure" && attempt == 1 {
				<-r.Context().Done() // interrupt the replacement download in the failure scenario
				return
			}
			http.ServeContent(w, r, asset.FileName, time.Time{}, bytes.NewReader(archive))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mirror.Close()
	defer releaseOnce.Do(func() { close(releaseSlow) })

	jar, _ := cookiejar.New(nil)
	b := &binarySite{t: t, bin: bin, panelDir: t.TempDir(), serverDir: t.TempDir(),
		addr: fmt.Sprintf("127.0.0.1:%d", frptest.Port(t)), http: &http.Client{Jar: jar, Timeout: 3 * time.Second}, setup: "apply-stages-test-token"}
	panel := b.panel()
	defer panel.stop(syscall.SIGTERM)
	b.call("POST", "/auth/setup", obj{"setup_token": b.setup, "username": "stages-test", "password": "apply-stages-test-password"}, 201)
	b.call("PATCH", "/settings", obj{"frp_download_mirror": mirror.URL + "/slow"}, 200)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws://"+b.addr+"/api/v1/ws", &websocket.DialOptions{
		HTTPClient: b.http, HTTPHeader: http.Header{"Origin": {"http://" + b.addr}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	var msg struct {
		Type, Topic string
		EntityID    string    `json:"entity_id"`
		At          time.Time `json:"at"`
	}
	if err := wsjson.Read(ctx, ws, &msg); err != nil || msg.Type != "ready" {
		t.Fatalf("WebSocket 未就绪：%+v / %v", msg, err)
	}
	if err := wsjson.Write(ctx, ws, obj{"type": "subscribe", "topics": []string{"instance.changed"}}); err != nil {
		t.Fatal(err)
	}
	side := b.agent(b.serverDir, "http://"+b.addr, b.code(obj{"node_name": "stages-agent", "role": "frps"}))
	defer side.stop(syscall.SIGTERM)
	nid := b.online(b.serverDir)
	port := frptest.Port(t)
	iid := b.call("POST", "/frps", obj{"node_id": nid, "name": "stages-frps", "public_host": "127.0.0.1", "bind_addr": "127.0.0.1", "bind_port": port}, 201)["id"].(string)
	getSync := func() obj { return b.call("GET", "/instances/"+iid, nil, 200)["sync"].(obj) }
	var stageAt time.Time
	frptest.Eventually(t, "API 显示 downloading", func() bool {
		s := getSync()
		if s["status"] != "applying" || s["stage"] != "downloading" || slowHits.Load() == 0 {
			return false
		}
		stageAt, err = time.Parse(time.RFC3339Nano, s["stage_at"].(string))
		return err == nil
	})
	for {
		if err := wsjson.Read(ctx, ws, &msg); err != nil {
			t.Fatalf("未收到下载阶段的 instance.changed: %v", err)
		}
		if msg.Type == "event" && msg.Topic == "instance.changed" && msg.EntityID == iid && !msg.At.Before(stageAt) {
			break
		}
	}
	oldRevision := getSync()["latest_revision"].(float64)
	if mode == "failure" {
		releaseOnce.Do(func() { close(releaseSlow) })
		frptest.Eventually(t, "下载失败后不返回 stage 或 stage_at", func() bool {
			s := getSync()
			return s["status"] == "failed" && s["stage"] == nil && s["stage_at"] == nil
		})
	}
	b.call("PATCH", "/settings", obj{"frp_download_mirror": mirror.URL + "/good"}, 200)
	b.call("POST", "/instances/"+iid+"/redeploy", obj{}, 202)
	if mode != "failure" {
		select {
		case <-goodStarted:
			t.Fatal("旧下载还没结束，未重启却已开始使用新地址")
		case <-time.After(800 * time.Millisecond):
		}
		if s := getSync(); s["status"] != "applying" || s["stage"] != "downloading" {
			t.Fatalf("旧下载仍未结束，应继续显示 downloading：%+v", s)
		}
	}
	if mode == "queued_without_restart" {
		releaseOnce.Do(func() { close(releaseSlow) }) // represent old download failure/timeout
	} else {
		if mode == "failure" {
			select {
			case <-goodStarted:
			case <-time.After(20 * time.Second):
				t.Fatal("重新下发未访问新镜像")
			}
		}
		side.stop(syscall.SIGTERM)
		side = b.agent(b.serverDir, "http://"+b.addr, "")
		defer side.stop(syscall.SIGTERM)
	}
	select {
	case <-oldRetried:
		t.Fatal("重新下发后启动时又访问了旧镜像")
	case <-goodStarted:
	case <-time.After(20 * time.Second):
		t.Fatal("重新下发未访问新镜像")
	}
	if mode == "queued_then_restart" {
		for i := int32(1); i <= 2; i++ {
			select {
			case got := <-newAttempts:
				if got != i {
					t.Fatalf("新地址请求次序：%d, want %d", got, i)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("重连后未重试同一新修订")
			}
			if got := getSync()["latest_revision"]; got != oldRevision+1 {
				t.Fatalf("重复重连生成额外修订：%v", got)
			}
			side.stop(syscall.SIGTERM)
			side = b.agent(b.serverDir, "http://"+b.addr, "")
			defer side.stop(syscall.SIGTERM)
		}
	}
	b.synced(iid)
	if got := getSync()["latest_revision"]; got != oldRevision+1 {
		t.Fatalf("应该只生成一次重新下发修订：%v", got)
	}
	if slowHits.Load() != 1 {
		t.Fatalf("改镜像前缀后仍然访问旧地址：%d 次", slowHits.Load())
	}
	if mode != "failure" {
		return
	}
	t.Log("真实 API/WS 显示下载，失败清除步骤；改前缀重新下发并重启 agent 后只使用新地址")

	children := func(p *binaryProcess) string {
		pid := p.cmd.Process.Pid
		dir := fmt.Sprintf("/proc/%d/task", pid)
		tasks, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, task := range tasks {
			raw, _ := os.ReadFile(filepath.Join(dir, task.Name(), "children"))
			if got := strings.TrimSpace(string(raw)); got != "" {
				return got
			}
		}
		return ""
	}
	// A second process shares the agent's filesystem and network namespace.
	// It cannot bring up frps until the first process releases the state lock.
	second := b.agent(b.serverDir, "http://"+b.addr, "")
	defer second.stop(syscall.SIGTERM)
	frptest.Eventually(t, "第二个 agent 等待同一目录的锁", func() bool {
		dir := fmt.Sprintf("/proc/%d/fd", second.cmd.Process.Pid)
		fds, _ := os.ReadDir(dir)
		for _, fd := range fds {
			if target, _ := os.Readlink(filepath.Join(dir, fd.Name())); target == filepath.Join(b.serverDir, ".agent.lock") {
				return true
			}
		}
		return false
	})
	if got := children(second); got != "" {
		t.Fatalf("第二个 agent 意外拉起子进程：%s", got)
	}
	side.stop(syscall.SIGTERM)
	frptest.Eventually(t, "等待锁的 agent 接管并拉起 frps", func() bool {
		// Go may fork from a different OS thread. The listener confirms takeover.
		if children(second) == "" {
			return false
		}
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	})
}
