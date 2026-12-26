package instance_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin/frptest"
)

func detachServer(p *panel, nodeID, name string) string {
	p.t.Helper()
	return p.call("POST", "/frps", obj{"node_id": nodeID, "name": name, "public_host": "127.0.0.1", "bind_port": frptest.Port(p.t)}, 201)["id"].(string)
}

func detachClient(p *panel, nodeID, server, name string) string {
	p.t.Helper()
	id := p.call("POST", "/frpc", obj{"node_id": nodeID, "frps_id": server, "name": name}, 201)["id"].(string)
	// 模拟已有修订的离线设备，DELETE 必须排队，而不能走从未下发的快删。
	p.exec(`UPDATE instances SET latest_revision = 1 WHERE id = ?`, id)
	return id
}

func assertDetachBlocked(t *testing.T, body obj, field string, messages ...string) {
	t.Helper()
	e, ok := body["error"].(obj)
	if !ok || e["code"] != "instances_active" {
		t.Fatalf("应返回 instances_active: %v", body)
	}
	for _, f := range e["fields"].([]any) {
		f := f.(obj)
		if f["field"] == field {
			matches := true
			for _, part := range messages {
				matches = matches && strings.Contains(f["message"].(string), part)
			}
			if matches {
				return
			}
		}
	}
	t.Fatalf("没有指出阻塞对象 %s (%v): %v", field, messages, e)
}

func TestDetachLocalFrpsAndClients(t *testing.T) {
	t.Parallel()
	for _, n := range []int{1, 3} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			p := newPanel(t, nil)
			device := p.gw.add("双用途", "hybrid")
			want := map[string]bool{}
			// 数据库限制同一设备对单个 frps 至多一个 frpc；多个本地 frpc 按不同 frps 配对。
			for i := range n {
				suffix := fmt.Sprint(i)
				server := detachServer(p, device, "公网"+suffix)
				client := detachClient(p, device, server, "客户端"+suffix)
				p.call("DELETE", "/frpc/"+client, nil, 202)
				p.wantError("DELETE", "/frps/"+server, nil, 409, "frps_in_use")
				want[server], want[client] = true, true
			}
			path := "/nodes/" + device
			p.call("POST", path+"/detach", obj{"confirm_name": "双用途"}, 204)
			left := p.call("GET", path+"/orphans", nil, 200)["items"].([]any)
			for _, x := range left {
				r := x.(obj)
				id := r["instance_id"].(string)
				if !want[id] || r["detached_at"] == nil || r["removing"] != false {
					t.Fatalf("不正确的遗留记录: %v", r)
				}
				delete(want, id)
				p.call("GET", "/instances/"+id, nil, 404)
			}
			if len(want) != 0 {
				t.Fatalf("缺少遗留记录: %v", want)
			}
		})
	}
}

func TestDetachFrpsBlockers(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"remote", "local-active", "no-client"} {
		t.Run(scenario, func(t *testing.T) {
			p := newPanel(t, nil)
			device := p.gw.add("双用途", "hybrid")
			server := detachServer(p, device, "公网")
			id, name := server, "公网"
			switch scenario {
			case "remote":
				client := detachClient(p, device, server, "本地客户端")
				p.call("DELETE", "/frpc/"+client, nil, 202)
				other := p.gw.add("另一设备", "frpc")
				name = "外部客户端"
				id = detachClient(p, other, server, name)
				p.call("DELETE", "/frpc/"+id, nil, 202) // 即使也待删，不得解除其他节点上的依赖。
			case "local-active":
				name = "本地客户端"
				id = detachClient(p, device, server, name)
			}
			body := p.call("POST", "/nodes/"+device+"/detach", obj{"confirm_name": "双用途"}, 409)
			assertDetachBlocked(t, body, id, name)
			p.call("GET", "/instances/"+server, nil, 200)
			if p.gw.revoked != 0 {
				t.Fatal("未通过校验时不应吊销凭证")
			}
		})
	}
}

func TestDetachRejectsLegacyProxyReferences(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"隧道", "访问端"} {
		t.Run(kind, func(t *testing.T) {
			p := newPanel(t, nil)
			device := p.gw.add("失联设备", "frpc")
			other := p.gw.add("另一设备", "hybrid")
			server := detachServer(p, other, "公网")
			client := detachClient(p, device, server, "待删客户端")
			p.call("DELETE", "/frpc/"+client, nil, 202)
			p.exec(`INSERT INTO node_credentials (id, node_id, secret_hash, status, created_at) VALUES ('cred_guard', ?, zeroblob(32), 'active', 1)`, device)
			depID := "tun_legacy"
			if kind == "隧道" {
				p.exec(`INSERT INTO tunnels (id, frpc_id, frps_id, name, type, remote_port, created_at, updated_at)
					VALUES (?, ?, ?, '遗留隧道', 'tcp', 12345, 1, 1)`, depID, client, server)
			} else {
				target := detachClient(p, other, server, "目标客户端")
				p.exec(`INSERT INTO tunnels (id, frpc_id, frps_id, name, type, created_at, updated_at)
					VALUES ('tun_target', ?, ?, '其他节点的隧道', 'stcp', 1, 1)`, target, server)
				depID = "vis_legacy"
				p.exec(`INSERT INTO visitors (id, frpc_id, frps_id, target_tunnel_id, name, bind_port, created_at, updated_at)
					VALUES (?, ?, ?, 'tun_target', '遗留访问端', 12346, 1, 1)`, depID, client, server)
			}
			before, online, auditLen := p.get(client), p.gw.Online(device), len(p.audit.list())
			var credential string
			command := func() string {
				var status string
				if err := p.db.QueryRow(`SELECT status FROM node_commands WHERE node_id = ? AND type = 'instance.remove'`, device).Scan(&status); err != nil {
					t.Fatal(err)
				}
				return status
			}
			beforeCmd := command()
			path := "/nodes/" + device
			body := p.call("POST", path+"/detach", obj{"confirm_name": "失联设备"}, 409)
			assertDetachBlocked(t, body, client, "待删客户端", "遗留"+kind, depID, "请先删除")
			afterCmd := command()
			if err := p.db.QueryRow(`SELECT status FROM node_credentials WHERE id = 'cred_guard'`).Scan(&credential); err != nil {
				t.Fatal(err)
			}
			if p.gw.revoked != 0 || p.gw.Online(device) != online || credential != "active" || beforeCmd != afterCmd || len(p.audit.list()) != auditLen ||
				!reflect.DeepEqual(p.get(client), before) || len(p.call("GET", path+"/orphans", nil, 200)["items"].([]any)) != 0 {
				t.Fatal("拒绝前不得吊销凭证、更改连接或改写实例、命令及审计")
			}
		})
	}
}

func TestDetachSerializesWithClientMutation(t *testing.T) {
	t.Parallel()
	for _, create := range []bool{false, true} {
		t.Run(fmt.Sprintf("new-client=%v", create), func(t *testing.T) {
			p := newPanel(t, nil)
			device := p.gw.add("双用途", "hybrid")
			other := p.gw.add("另一设备", "frpc")
			server := detachServer(p, device, "公网")
			client := detachClient(p, device, server, "本地客户端")
			method, path, body := "DELETE", "/frpc/"+client, obj(nil)
			if create {
				p.call("DELETE", path, nil, 202)
				method, path, body = "POST", "/frpc", obj{"node_id": other, "frps_id": server, "name": "并发创建"}
			}
			detachPath, confirm := "/nodes/"+device+"/detach", obj{"confirm_name": "双用途"}
			start := make(chan struct{})
			request := func(method, path string, raw obj) <-chan *httptest.ResponseRecorder {
				out := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					<-start
					data, _ := json.Marshal(raw)
					rec := httptest.NewRecorder()
					p.h.ServeHTTP(rec, httptest.NewRequest(method, "/api/v1"+path, bytes.NewReader(data)))
					out <- rec
				}()
				return out
			}
			detach, mutation := request("POST", detachPath, confirm), request(method, path, body)
			close(start)
			d, m := <-detach, <-mutation
			switch {
			case create && d.Code == 204 && m.Code == 422:
				// detach 先拿写锁，随后创建看不到 frps。
			case create && d.Code == 409 && m.Code == 201:
				if p.gw.revoked != 0 || !p.get(client).Deleting || p.get(server).Deleting {
					t.Fatal("创建先完成时，解除管理不得留下部分结果")
				}
				var result obj
				if err := json.Unmarshal(m.Body.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				var rejected obj
				if err := json.Unmarshal(d.Body.Bytes(), &rejected); err != nil {
					t.Fatal(err)
				}
				assertDetachBlocked(t, rejected, result["id"].(string), "并发创建")
			case !create && d.Code == 204 && m.Code == 202:
			case !create && d.Code == 409 && m.Code == 202:
				p.call("POST", detachPath, confirm, 204) // detach 先拿写锁，待删除提交后可重试。
			default:
				t.Fatalf("非法的并发结果：detach %d %s，frpc %d %s", d.Code, d.Body.String(), m.Code, m.Body.String())
			}
		})
	}
}
