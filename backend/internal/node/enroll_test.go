package node_test

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/node"
)

func TestEnroll(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	code, hash := p.Code("设备", ""), hashOf(t, protocol.NewSecret())
	status, first := enroll(t, p, code, hash)
	if status != 200 || first.NodeID == "" || first.NodeName != "设备" {
		t.Fatalf("%d %+v", status, first)
	}
	// 响应丢失后用相同内容重试得到相同结果，且不会多出节点。
	if status, again := enroll(t, p, code, hash); status != 200 || again != first {
		t.Fatalf("重试: %d %+v", status, again)
	}
	if n := p.Count(`SELECT COUNT(*) FROM nodes`); n != 1 {
		t.Fatalf("节点数 %d", n)
	}
	if n := p.Count(`SELECT COUNT(*) FROM enrollments WHERE instr(code_hash, CAST(? AS BLOB)) > 0`, code); n != 0 {
		t.Fatal("数据库中保存了注册码原文")
	}
	if got := p.Audit.Actions(); !slices.Equal(got, []string{"enrollment.create", "node.enroll"}) {
		t.Fatalf("审计 %v", got)
	}
}

func TestEnrollRejected(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	reject := func(why, code, hash string) {
		t.Helper()
		before := p.Count(`SELECT COUNT(*) FROM nodes`)
		if status, out := enroll(t, p, code, hash); status != 401 || out.Error.Code != "invalid_enrollment" || out.NodeID != "" {
			t.Errorf("%s: %d %+v", why, status, out)
		}
		if after := p.Count(`SELECT COUNT(*) FROM nodes`); after != before {
			t.Errorf("%s: 创建了节点", why)
		}
	}
	fresh := func() string { return hashOf(t, protocol.NewSecret()) }

	reject("空注册码", "", fresh())
	reject("伪造的注册码", strings.Repeat("0", 32), fresh())

	used, hash := p.Code("used", ""), fresh()
	_, n := enroll(t, p, used, hash)
	reject("已使用的注册码配另一个密钥", used, fresh())
	reject("大小写不同的注册码", strings.ToUpper(used), hash)
	if status := p.Do("POST", "/nodes/"+n.NodeID+"/credential/revoke", nil, nil); status != 204 {
		t.Fatal(status)
	}
	reject("吊销后不能靠重试注册复活", used, hash)

	expired := p.Code("expired", "")
	if _, err := p.DB.Exec(`UPDATE enrollments SET expires_at = ? WHERE node_name = 'expired'`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	reject("过期的注册码", expired, fresh())

	late, lateHash := p.Code("late", ""), fresh()
	if status, _ := enroll(t, p, late, lateHash); status != 200 {
		t.Fatal(status)
	}
	if _, err := p.DB.Exec(`UPDATE enrollments SET expires_at = ? WHERE node_name = 'late'`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	reject("过期后重试相同内容", late, lateHash)

	deleted := p.Code("deleted", "")
	var list struct {
		Items []struct {
			ID       string
			NodeName string `json:"node_name"`
			Status   string
		}
	}
	p.Do("GET", "/enrollments", nil, &list)
	want := map[string]string{"used": "used", "expired": "expired", "deleted": "pending", "late": "used"}
	for _, e := range list.Items {
		if want[e.NodeName] != e.Status {
			t.Errorf("%s 的状态为 %s", e.NodeName, e.Status)
		}
		if e.NodeName == "deleted" {
			if status := p.Do("DELETE", "/enrollments/"+e.ID, nil, nil); status != 204 {
				t.Fatal(status)
			}
			if status := p.Do("DELETE", "/enrollments/"+e.ID, nil, nil); status != 404 {
				t.Fatalf("重复作废: %d", status)
			}
		}
	}
	if len(list.Items) != len(want) {
		t.Fatalf("%+v", list)
	}
	reject("已作废的注册码", deleted, fresh())
}

func TestEnrollBadHash(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	code := p.Code("a", "")
	good := hashOf(t, protocol.NewSecret())
	for _, hash := range []string{"", "00", good + "00", strings.ToUpper(good[:63]) + "A", strings.Repeat("z", 64)} {
		if status, out := enroll(t, p, code, hash); status != 422 {
			t.Errorf("%q: %d %+v", hash, status, out)
		}
	}
	// 无效请求不消耗注册码。
	if status, _ := enroll(t, p, code, good); status != 200 {
		t.Fatal(status)
	}
	// 同一密钥不能用于第二个节点。
	if status, out := enroll(t, p, p.Code("b", ""), good); status != 409 || out.Error.Code != "secret_reused" {
		t.Fatalf("%d %+v", status, out)
	}
}

// 多台设备同时抢用一个注册码，只有一台成功。
func TestEnrollConcurrent(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	code := p.Code("race", "")
	const n = 20
	hashes := make([]string, n)
	for i := range hashes {
		hashes[i] = hashOf(t, protocol.NewSecret())
	}
	var mu sync.Mutex
	got := map[int]int{}
	var wg sync.WaitGroup
	for _, h := range hashes {
		wg.Go(func() {
			status, _ := enroll(t, p, code, h)
			mu.Lock()
			defer mu.Unlock()
			got[status]++
		})
	}
	wg.Wait()
	if got[200] != 1 || got[401] != n-1 {
		t.Fatalf("结果 %v", got)
	}
	if nodes, creds := p.Count(`SELECT COUNT(*) FROM nodes`), p.Count(`SELECT COUNT(*) FROM node_credentials`); nodes != 1 || creds != 1 {
		t.Fatalf("节点 %d 凭证 %d", nodes, creds)
	}
}

// 重新接入保留节点，旧凭证与旧连接立即失效。
func TestReEnroll(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	old := newNode(t, p, "a")
	conn := connect(t, p, old)
	secret := protocol.NewSecret()
	status, out := enroll(t, p, p.Code("", old.nodeID), hashOf(t, secret))
	if status != 200 || out.NodeID != old.nodeID || out.NodeName != "a" {
		t.Fatalf("%d %+v", status, out)
	}
	conn.closed(protocol.CloseCredentialRevoked)
	if _, status := dial(t, p, "Bearer "+old.String()); status != 401 {
		t.Fatalf("旧凭证: %d", status)
	}
	connect(t, p, credential{old.nodeID, secret})
}

// 审计写不进去时整个注册回滚，注册码仍可用。
func TestEnrollAtomic(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	code, hash := p.Code("a", ""), hashOf(t, protocol.NewSecret())
	p.Audit.Fail(errors.New("audit down"))
	if status, _ := enroll(t, p, code, hash); status != 500 {
		t.Fatal(status)
	}
	if n := p.Count(`SELECT COUNT(*) FROM nodes`); n != 0 {
		t.Fatal("残留了节点")
	}
	p.Audit.Fail(nil)
	if status, _ := enroll(t, p, code, hash); status != 200 {
		t.Fatal(status)
	}
}

func TestEnrollNames(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	long := strings.Repeat("名", node.FreeNameMax)
	codes := []string{p.Code(long, ""), p.Code(long, ""), p.Code(long, "")}
	want := []string{long, long[:len(long)-6] + "-2", long[:len(long)-6] + "-3"}
	for i, code := range codes {
		if _, out := enroll(t, p, code, hashOf(t, protocol.NewSecret())); out.NodeName != want[i] {
			t.Errorf("第 %d 个: %q", i, out.NodeName)
		}
	}
	for _, in := range []map[string]any{
		{},
		{"node_name": "x"},
		{"node_name": "x", "role": "root"},
		{"node_name": " ", "role": "frpc"},
		{"node_name": "a\nb", "role": "frpc"},
		{"node_name": strings.Repeat("x", 65), "role": "frpc"},
		{"node_name": "x", "role": "frpc", "expires_in_minutes": 4},
		{"node_name": "x", "role": "frpc", "expires_in_minutes": 1441},
		{"node_id": "nod_x", "node_name": "x"},
	} {
		if status := p.Do("POST", "/enrollments", in, nil); status != 422 {
			t.Errorf("%v: %d", in, status)
		}
	}
	if status := p.Do("POST", "/enrollments", map[string]any{"node_name": long, "role": "frpc"}, nil); status != 409 {
		t.Errorf("重名: %d", status)
	}
	if status := p.Do("POST", "/enrollments", map[string]any{"node_id": "nod_x"}, nil); status != 404 {
		t.Errorf("节点不存在: %d", status)
	}
}
