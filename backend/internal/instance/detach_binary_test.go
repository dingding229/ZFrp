package instance_test

import (
	"crypto/rand"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin"
	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin/frptest"
)

// TestE2EHybridDetach 使用正式 panel/agent CLI；由 check 或手动提供 ZFRP_E2E_BINARY。
func TestE2EHybridDetach(t *testing.T) {
	bin := os.Getenv("ZFRP_E2E_BINARY")
	if bin == "" {
		t.Skip("设置 ZFRP_E2E_BINARY 运行真实程序联调")
	}
	jar, _ := cookiejar.New(nil)
	b := &binarySite{t: t, bin: bin, panelDir: t.TempDir(), clientDir: t.TempDir(),
		addr: fmt.Sprintf("127.0.0.1:%d", frptest.Port(t)), setup: rand.Text(), http: &http.Client{Jar: jar, Timeout: 3 * time.Second}}
	asset := frptest.Asset(t)
	versions, err := frpbin.New(filepath.Join(b.clientDir, "versions"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := versions.Ensure(t.Context(), asset, nil); err != nil {
		t.Fatal(err)
	}
	b.panel()
	b.call("POST", "/auth/setup", obj{"setup_token": b.setup, "username": "detach-test", "password": rand.Text()}, 201)
	relay := newBinaryRelay(t, "http://"+b.addr)
	device := b.agent(b.clientDir, relay.URL, b.code(obj{"node_name": "双用途", "role": "hybrid"}))
	nodeID := b.online(b.clientDir)
	server := b.call("POST", "/frps", obj{"node_id": nodeID, "name": "同设备 frps", "public_host": "127.0.0.1", "bind_port": frptest.Port(t)}, 201)["id"].(string)
	client := b.call("POST", "/frpc", obj{"node_id": nodeID, "frps_id": server}, 201)["id"].(string)
	b.synced(server)
	b.synced(client)
	b.loggedIn(client)

	relay.block(true)
	b.waitOnline(nodeID, false)
	path := "/nodes/" + nodeID
	b.call("DELETE", "/frpc/"+client, nil, 202)
	if body := b.call("DELETE", "/frps/"+server, nil, 409); body["error"].(obj)["code"] != "frps_in_use" {
		t.Fatalf("frps 普通删除规则不应改变: %v", body)
	}
	_, credential := b.identity(b.clientDir)
	b.call("POST", path+"/detach", obj{"confirm_name": "双用途"}, 204)
	b.rejected(nodeID, credential)
	for _, id := range []string{server, client} {
		b.call("GET", "/instances/"+id, nil, 404)
		b.call("DELETE", path+"/orphans/"+id, nil, 409)
		if b.absent(id) {
			t.Fatalf("解除管理不得删除本地目录: %s", id)
		}
	}

	device.stop(syscall.SIGTERM)
	relay.block(false)
	b.agent(b.clientDir, relay.URL, b.code(obj{"node_id": nodeID}))
	b.waitOnline(nodeID, true)
	orphans := b.call("GET", path+"/orphans", nil, 200)["items"].([]any)
	seen := map[string]bool{}
	for _, item := range orphans {
		r := item.(obj)
		id := r["instance_id"].(string)
		if r["detached_at"] != nil || r["removing"] != false || b.absent(id) {
			t.Fatalf("重新接入不得自动移除遗留实例: %v", r)
		}
		seen[id] = true
	}
	if len(orphans) != 2 || !seen[server] || !seen[client] {
		t.Fatalf("frps 与 frpc 都应等待管理员确认: %v", orphans)
	}
	for _, id := range []string{client, server} {
		b.call("DELETE", path+"/orphans/"+id, nil, 202)
		frptest.Eventually(t, "确认后移除 "+id, func() bool { return b.absent(id) })
	}
	frptest.Eventually(t, "移除结果已清理两个遗留记录", func() bool {
		return len(b.call("GET", path+"/orphans", nil, 200)["items"].([]any)) == 0
	})
}
