package instance_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin/frptest"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/frps"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

// commands 返回发给某实例的命令类型，按入队顺序。
func (p *panel) commands(instanceID string) (types []string, last int64) {
	p.t.Helper()
	rows, err := p.db.Query(`SELECT rowid, type, payload_enc FROM node_commands ORDER BY rowid`)
	if err != nil {
		p.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var typ string
		var raw []byte
		if err := rows.Scan(&id, &typ, &raw); err != nil {
			p.t.Fatal(err)
		}
		var in struct {
			InstanceID string `json:"instance_id"`
		}
		if json.Unmarshal(raw, &in); in.InstanceID == instanceID {
			types, last = append(types, typ), id
		}
	}
	return types, last
}

func (p *panel) exec(query string, args ...any) {
	p.t.Helper()
	if _, err := p.db.Exec(query, args...); err != nil {
		p.t.Fatal(err)
	}
}

func applyOf(id string) func(protocol.Type, string) bool {
	return func(t protocol.Type, target string) bool { return t == protocol.TypeInstanceApply && target == id }
}

// 状态先到、结果后到：修订保持进行中，期间的改动不下发；之后到达的旧快照不能让状态倒退。
func TestRevisionEndsOnlyWithResult(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	old := s.gw.report(s.device, s.frpc)
	b, remoteB := frptest.Echo(t, "B"), frptest.Port(t)
	s.gw.holdResults(applyOf(s.frpc))
	s.setTunnels(s.frpc, s.tunnel, proxy("tun_b", b, remoteB))
	s.works(remoteB, "B")
	frptest.Eventually(t, "结果被扣住，状态已上报", func() bool {
		i := s.get(s.frpc)
		return s.gw.heldCount() == 1 && i.AppliedRevision == i.LatestRevision
	})
	first := s.get(s.frpc)
	if first.Sync.Status != "applying" || s.revisions(s.frpc)[0] != "applying" {
		t.Fatalf("没有结果时修订不应结束: %+v", first.Sync)
	}
	sent, _ := s.commands(s.frpc)
	remoteC := frptest.Port(t)
	s.setTunnels(s.frpc, s.tunnel, proxy("tun_b", b, remoteB), proxy("tun_c", b, remoteC))
	time.Sleep(time.Second)
	if now, _ := s.commands(s.frpc); len(now) != len(sent) || s.get(s.frpc).LatestRevision != first.LatestRevision {
		t.Fatalf("上一条命令没有结果就下发了新的修订: %v", now)
	}

	s.gw.release()
	s.gw.deliver(protocol.TypeInstanceStatus, s.device, "", protocol.InstanceStatus{Instances: []protocol.InstanceReport{old}, Full: true}, nil)
	if now := s.get(s.frpc); now.AppliedRevision < first.LatestRevision {
		t.Fatalf("旧快照让状态倒退: %+v", now)
	}
	s.works(remoteC, "B")
	s.waitSync(s.frpc, "synced")
	if got := s.get(s.frpc).LatestRevision; got != first.LatestRevision+1 {
		t.Fatalf("期间的改动应合并为一个修订，实际 %d", got-first.LatestRevision)
	}
	for _, st := range s.revisions(s.frpc) {
		if st != "applied" {
			t.Fatalf("修订状态: %v", s.revisions(s.frpc))
		}
	}
}

// 被判为过旧的启停与移除不重发，按当前目标用更大的序号重新下发。
func TestStaleCommandFollowsCurrentTarget(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.exec(`UPDATE instances SET latest_seq = 0 WHERE id = ?`, s.frpc)
	before, _ := s.commands(s.frpc)
	s.gw.holdResults(func(typ protocol.Type, _ string) bool { return typ == protocol.TypeInstanceControl })
	s.call("POST", "/instances/"+s.frpc+"/control", obj{"action": "stop"}, 202)
	frptest.Eventually(t, "启停的结果被扣住", func() bool { return s.gw.heldCount() == 1 })
	// 结果未到时，上报中的旧期望状态不能触发多余的启停。
	s.gw.deliver(protocol.TypeInstanceStatus, s.device, "", protocol.InstanceStatus{Instances: s.gw.reports(s.device), Full: true}, nil)
	if now, _ := s.commands(s.frpc); len(now) != len(before)+1 {
		t.Fatalf("启停命令还没有结果就再次下发: %v", now[len(before):])
	}
	s.gw.release()
	frptest.Eventually(t, "停止", func() bool {
		i := s.get(s.frpc)
		return i.ActualState == "stopped" && i.Sync.Status == "synced"
	})
	after, _ := s.commands(s.frpc)
	if got := after[len(before):]; !slices.Equal(got, []string{"instance.control", "instance.apply"}) {
		t.Fatalf("应以新的下发带上期望状态，不重发启停: %v", got)
	}

	s.tunnels.mu.Lock()
	delete(s.tunnels.byClient, s.frpc)
	s.tunnels.mu.Unlock()
	s.exec(`UPDATE instances SET latest_seq = 0 WHERE id = ?`, s.frpc)
	s.call("DELETE", "/frpc/"+s.frpc, nil, 202)
	frptest.Eventually(t, "删除", func() bool { return len(s.call("GET", "/frpc", nil, 200)["items"].([]any)) == 0 })
	final, _ := s.commands(s.frpc)
	if got := final[len(after):]; !slices.Equal(got, []string{"instance.remove", "instance.remove"}) {
		t.Fatalf("应下发新的移除命令: %v", got)
	}
}

// frpc 只在所依赖的 frps 用最新配置运行之后才下发，首次下发也一样。
func TestClientWaitsForServer(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.call("POST", "/instances/"+s.frps+"/control", obj{"action": "stop"}, 202)
	frptest.Eventually(t, "frps 停止", func() bool { return s.get(s.frps).ActualState == "stopped" })
	other := s.gw.add("新设备", "frpc")
	s.gw.start(other)
	fresh := s.call("POST", "/frpc", obj{"node_id": other, "frps_id": s.frps}, 201)["id"].(string)
	frptest.Eventually(t, "首次下发等待 frps", func() bool { return strings.Contains(s.get(fresh).Sync.Error, "主服务器") })
	if sent, _ := s.commands(fresh); len(sent) != 0 {
		t.Fatalf("frps 停止时不应下发: %v", sent)
	}
	s.call("POST", "/instances/"+s.frps+"/control", obj{"action": "start"}, 202)
	s.waitSync(fresh, "synced")

	// frps 已换用新 token，但结果还没有送达。
	before, _ := s.commands(s.frpc)
	s.gw.holdResults(applyOf(s.frps))
	s.call("POST", "/frps/"+s.frps+"/rotate-token", obj{}, 202)
	frptest.Eventually(t, "frps 已执行", func() bool { return s.gw.heldCount() == 1 })
	time.Sleep(time.Second)
	if now, _ := s.commands(s.frpc); len(now) != len(before) {
		t.Fatal("frps 确认生效之前就向 frpc 下发了新 token")
	}
	_, server := s.commands(s.frps)
	s.gw.release()
	frptest.Eventually(t, "两台 frpc 都切换", func() bool {
		_, a := s.commands(s.frpc)
		_, b := s.commands(fresh)
		return a > server && b > server && s.get(s.frpc).Sync.Status == "synced" && s.get(fresh).Sync.Status == "synced"
	})
	s.works(s.remote, "A")
}

// 另一台 frps 虽已改用新端口，但配置没有生效、仍占着旧端口。
func TestWaitsForPortStillInUse(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	s.call("PATCH", "/frps/"+s.frps, obj{"bind_port": busy.Addr().(*net.TCPAddr).Port}, 200)
	s.waitSync(s.frps, "failed")
	second := s.call("POST", "/frps", obj{"node_id": s.server, "name": "接手端口", "public_host": "127.0.0.1", "bind_addr": "127.0.0.1", "bind_port": s.bind}, 201)["id"].(string)
	frptest.Eventually(t, "说明占用方", func() bool { return strings.Contains(s.get(second).Sync.Error, "主服务器") })
	if sent, _ := s.commands(second); len(sent) != 0 {
		t.Fatalf("端口释放之前不应下发: %v", sent)
	}
	s.works(s.remote, "A")
	s.call("PATCH", "/frps/"+s.frps, obj{"bind_port": frptest.Port(t)}, 200)
	s.waitSync(s.frps, "synced")
	s.waitSync(second, "synced")
	if st := s.revisions(second); len(st) != 1 || st[0] != "applied" {
		t.Fatalf("应一次成功: %v", st)
	}
}

type spyChecker struct {
	reject   bool
	proposed []frps.Server
}

func (c *spyChecker) CheckServerChange(ctx context.Context, q store.Querier, p frps.Server) error {
	c.proposed = append(c.proposed, p)
	var n int // 在调用方的事务中执行
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM frps_servers WHERE id = ? AND bind_port = ?`, p.ID, p.BindPort).Scan(&n); err != nil || n != 0 {
		return fmt.Errorf("应在写入新值之前调用: %d %w", n, err)
	}
	if c.reject {
		return apierr.Conflict("tunnels_affected", "冲突")
	}
	return nil
}

// 隧道检查拒绝时，服务器、端口范围、下发登记与审计都不变。
func TestRejectedServerChangeLeavesNoTrace(t *testing.T) {
	t.Parallel()
	p := newPanel(t, notImplemented{})
	spy := &spyChecker{}
	p.servers.RegisterTunnelChecker(spy)
	node := p.gw.add("服务器", "frps")
	create := func(name string, port int, status int) obj {
		return p.call("POST", "/frps", obj{"node_id": node, "name": name, "public_host": "a.example", "bind_port": port,
			"allow_ports": []obj{{"start": 100, "end": 200}}}, status)
	}
	id := create("甲", 7000, 201)["id"].(string)
	if len(spy.proposed) != 1 || spy.proposed[0].ID != "" || spy.proposed[0].NodeID != node || spy.proposed[0].BindPort != 7000 {
		t.Fatalf("新建时没有用拟保存的内容检查: %+v", spy.proposed)
	}
	p.exec(`UPDATE instances SET deploy_requested_at = NULL, deploy_reason = ''`)
	snapshot := func() (out []string) {
		for _, table := range []string{"instances", "frps_servers", "frps_allow_ports"} {
			rows, err := p.db.Query(`SELECT * FROM ` + table + ` ORDER BY 1, 2`)
			if err != nil {
				t.Fatal(err)
			}
			cols, _ := rows.Columns()
			for rows.Next() {
				v := make([]any, len(cols))
				ptr := make([]any, len(cols))
				for i := range v {
					ptr[i] = &v[i]
				}
				if err := rows.Scan(ptr...); err != nil {
					t.Fatal(err)
				}
				out = append(out, fmt.Sprint(table, v))
			}
			rows.Close()
		}
		return append(out, p.audit.list()...)
	}
	before := snapshot()
	spy.reject = true
	p.wantError("PATCH", "/frps/"+id, obj{"name": "乙", "bind_port": 7001, "allow_ports": []obj{{"start": 1, "end": 2}}}, 409, "tunnels_affected")
	if e := create("丙", 7002, 409)["error"].(obj); e["code"] != "tunnels_affected" {
		t.Fatalf("新建: %v", e)
	}
	if after := snapshot(); !reflect.DeepEqual(before, after) {
		t.Fatalf("被拒绝的修改留下了痕迹：\n%v\n%v", before, after)
	}
	if last := spy.proposed[1]; last.ID != id || last.BindPort != 7001 || len(last.AllowPorts) != 1 || last.AllowPorts[0].End != 2 {
		t.Fatalf("检查用的不是拟议内容: %+v", last)
	}
}

func (s *site) orphans() []any {
	return s.call("GET", "/nodes/"+s.device+"/orphans", nil, 200)["items"].([]any)
}

func (s *site) dropTunnels() {
	s.tunnels.mu.Lock()
	defer s.tunnels.mu.Unlock()
	delete(s.tunnels.byClient, s.frpc)
}

// 永久失联的设备：解除管理后删除得以结束；设备再次出现时等待人工确认，不自动恢复或删除。
func TestDetach(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	path, confirm := "/nodes/"+s.device+"/detach", obj{"confirm_name": "家里"}
	s.wantError("POST", path, confirm, 409, "node_online")
	s.gw.nodes[s.device].stop()
	s.wantError("POST", path, obj{"confirm_name": "别的"}, 422, "validation_failed")
	s.wantError("POST", "/nodes/nod_x/detach", confirm, 404, "not_found")
	s.wantError("POST", path, confirm, 409, "instances_active")
	s.dropTunnels()
	s.call("DELETE", "/frpc/"+s.frpc, nil, 202)
	if out := s.call("GET", "/frpc/"+s.frpc, nil, 200)["instance"].(obj); out["deleting"] != true || out["deleting_at"] == nil {
		t.Fatalf("应显示等待设备确认: %v", out)
	}
	var seq int64
	if err := s.db.QueryRow(`SELECT latest_seq FROM instances WHERE id = ?`, s.frpc).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	s.call("POST", path, confirm, 204)
	if list := s.call("GET", "/frpc", nil, 200)["items"].([]any); len(list) != 0 {
		t.Fatalf("删除没有结束: %v", list)
	}
	list := s.orphans()
	if len(list) != 1 || list[0].(obj)["instance_id"] != s.frpc || list[0].(obj)["detached_at"] == nil || list[0].(obj)["name"] == "" || list[0].(obj)["removing"] != false {
		t.Fatalf("应保留为已解除管理的记录: %v", list)
	}
	var report string
	if err := s.db.QueryRow(`SELECT report FROM orphan_instances WHERE instance_id = ?`, s.frpc).Scan(&report); err != nil || !strings.Contains(report, fmt.Sprintf(`"highest_seq":%d`, seq)) {
		t.Fatalf("没有保留最大序号 %d: %s %v", seq, report, err)
	}
	var open int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM node_commands WHERE node_id = ? AND status IN ('pending', 'sent')`, s.device).Scan(&open); err != nil || open != 0 {
		t.Fatalf("仍有未结束的命令: %d %v", open, err)
	}
	if !slices.Contains(s.audit.list(), "node.detach") {
		t.Fatal("没有写审计")
	}
	s.wantError("DELETE", "/nodes/"+s.device+"/orphans/"+s.frpc, nil, 409, "detached")
	if refs, err := s.inst.OrphanInstances(t.Context()); err != nil || len(refs) != 0 {
		t.Fatalf("设备再次出现之前不应计入: %v %v", refs, err)
	}

	before, _ := s.commands(s.frpc)
	s.gw.start(s.device)
	s.works(s.remote, "A") // 设备上的 frp 一直没有停止
	time.Sleep(time.Second)
	if now, _ := s.commands(s.frpc); len(now) != len(before) {
		t.Fatalf("设备再次出现时不应自动下发命令: %v", now)
	}
	if list := s.orphans(); len(list) != 1 || list[0].(obj)["detached_at"] != nil || !s.gw.hasEvent("instance.orphan_found") {
		t.Fatalf("应等待确认: %v", list)
	}
	want := []instance.OrphanRef{{NodeID: s.device, InstanceID: s.frpc}}
	if refs, err := s.inst.OrphanInstances(t.Context()); err != nil || !slices.Equal(refs, want) {
		t.Fatalf("%v %v", refs, err)
	}
	s.call("DELETE", "/nodes/"+s.device+"/orphans/"+s.frpc, nil, 202)
	frptest.Eventually(t, "确认后移除", func() bool { return len(s.orphans()) == 0 && frptest.Read(s.remote) == "" })
}

// restored 模拟恢复备份：未结束的命令全部作废，没有结果。重复调用的效果相同。
func (s *site) restored() {
	s.t.Helper()
	s.exec(`UPDATE node_commands SET status = 'expired' WHERE status IN ('pending', 'sent')`)
	var before string
	for n := range 2 {
		if err := s.db.Tx(s.t.Context(), func(tx *sql.Tx) error { return instance.ResetAfterRestore(s.t.Context(), tx) }); err != nil {
			s.t.Fatal(err)
		}
		var now string
		if err := s.db.QueryRow(`SELECT (SELECT json_group_array(json_array(id, deploy_requested_at, deploy_reason, remove_command_id, deleting_at, latest_seq)) FROM instances)
			|| (SELECT json_group_array(json_array(instance_id, revision, status, finished_at)) FROM config_revisions)
			|| (SELECT json_group_array(json_array(instance_id, removing_at, remove_command_id)) FROM orphan_instances)`).Scan(&now); err != nil {
			s.t.Fatal(err)
		}
		if n > 0 && now != before {
			s.t.Fatalf("重复调用的结果不同：\n%s\n%s", before, now)
		}
		before = now
		time.Sleep(5 * time.Millisecond)
	}
}

// 恢复旧备份时有进行中的修订，而设备见过更大的序号与修订号。
func TestRestoreWithOpenRevision(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.call("POST", "/instances/"+s.frpc+"/redeploy", nil, 202)
	frptest.Eventually(t, "推进设备上的序号", func() bool {
		return s.get(s.frpc).Sync.Status == "synced" && s.gw.report(s.device, s.frpc).HighestSeq >= 2
	})
	device := s.gw.report(s.device, s.frpc)
	s.gw.nodes[s.device].stop()
	s.exec(`DELETE FROM config_revisions WHERE instance_id = ? AND revision > 1`, s.frpc)
	s.exec(`UPDATE config_revisions SET status = 'applying', finished_at = NULL WHERE instance_id = ?`, s.frpc)
	s.exec(`UPDATE instances SET latest_revision = 1, applied_revision = 0, latest_seq = 1, observed_seq = 0 WHERE id = ?`, s.frpc)
	s.restored()
	s.gw.start(s.device)
	frptest.Eventually(t, "从设备的最大值之后重新下发", func() bool {
		i, rep := s.get(s.frpc), s.gw.report(s.device, s.frpc)
		return i.Sync.Status == "synced" && i.AppliedRevision > device.HighestRevision && rep.AppliedRevision == i.AppliedRevision && rep.HighestSeq > device.HighestSeq
	})
	s.works(s.remote, "A")
}

// 恢复的备份中有正在移除的实例：重新下发移除，不能重新下发配置。
func TestRestoreWithPendingRemoval(t *testing.T) {
	t.Parallel()
	onlyRemoved := func(s *site, sent int) {
		s.t.Helper()
		s.gw.start(s.device)
		frptest.Eventually(s.t, "移除", func() bool {
			return s.gw.report(s.device, s.frpc).InstanceID == "" && len(s.orphans()) == 0 && len(s.call("GET", "/frpc", nil, 200)["items"].([]any)) == 0
		})
		now, _ := s.commands(s.frpc)
		for _, typ := range now[sent:] {
			if typ != "instance.remove" {
				s.t.Fatalf("不应下发 %v", now[sent:])
			}
		}
	}
	t.Run("正在删除的实例", func(t *testing.T) {
		t.Parallel()
		s := newSite(t)
		s.gw.nodes[s.device].stop()
		s.dropTunnels()
		s.call("DELETE", "/frpc/"+s.frpc, nil, 202)
		s.exec(`UPDATE instances SET latest_seq = 0 WHERE id = ?`, s.frpc)
		s.restored()
		sent, _ := s.commands(s.frpc)
		onlyRemoved(s, len(sent))
	})
	t.Run("已确认移除的未记录实例", func(t *testing.T) {
		t.Parallel()
		s := newSite(t)
		s.gw.nodes[s.device].stop()
		s.exec(`DELETE FROM instances WHERE id = ?`, s.frpc)
		s.gw.start(s.device)
		frptest.Eventually(t, "登记", func() bool { return len(s.orphans()) == 1 })
		s.gw.nodes[s.device].stop()
		s.call("DELETE", "/nodes/"+s.device+"/orphans/"+s.frpc, nil, 202)
		s.restored()
		sent, _ := s.commands(s.frpc)
		onlyRemoved(s, len(sent))
	})
}

// 备份早于首次下发：面板没有任何修订，设备上却在运行。离线时删除也必须等设备移除并留下墓碑。
func TestDeleteAfterRestoringOlderBackup(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	n := s.gw.nodes[s.device]
	n.stop()
	s.exec(`DELETE FROM config_revisions WHERE instance_id = ?`, s.frpc)
	s.exec(`UPDATE instances SET latest_revision = 0, applied_revision = 0, latest_seq = 0, observed_seq = 0, actual_state = 'unknown', status_at = NULL WHERE id = ?`, s.frpc)
	s.restored()
	s.dropTunnels()
	s.call("DELETE", "/frpc/"+s.frpc, nil, 202)
	if i := s.get(s.frpc); !i.Deleting {
		t.Fatalf("应等待设备确认: %+v", i)
	}
	s.gw.start(s.device)
	frptest.Eventually(t, "设备移除", func() bool {
		return len(s.call("GET", "/frpc", nil, 200)["items"].([]any)) == 0 && s.gw.report(s.device, s.frpc).InstanceID == "" && frptest.Read(s.remote) == ""
	})
	raw, err := os.ReadFile(filepath.Join(n.dir, "tombstones.json"))
	if err != nil || !strings.Contains(string(raw), s.frpc) || len(s.orphans()) != 0 {
		t.Fatalf("没有留下墓碑: %s %v", raw, err)
	}
}

// 凭证失效时网关取消处理函数的 ctx，此后旧连接送来的内容都不能写入。
func TestCancelledHandlerWritesNothing(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.gw.holdResults(applyOf(s.frpc))
	s.call("POST", "/instances/"+s.frpc+"/redeploy", nil, 202)
	frptest.Eventually(t, "结果被扣住，状态已上报", func() bool {
		i := s.get(s.frpc)
		return s.gw.heldCount() == 1 && i.AppliedRevision == i.LatestRevision
	})
	s.gw.nodes[s.device].stop()
	var cmd string
	if err := s.db.QueryRow(`SELECT command_id FROM config_revisions WHERE instance_id = ? ORDER BY revision DESC LIMIT 1`, s.frpc).Scan(&cmd); err != nil {
		t.Fatal(err)
	}
	rep := s.gw.report(s.device, s.frpc)
	rep.HighestSeq, rep.HighestRevision, rep.LastError = rep.HighestSeq+10, rep.HighestRevision+10, "旧连接"
	extra := rep
	extra.InstanceID = "ins_unknown"
	before, revisions := s.get(s.frpc), s.revisions(s.frpc)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for typ, payload := range map[protocol.Type]any{
		protocol.TypeInstanceStatus: protocol.InstanceStatus{Instances: []protocol.InstanceReport{rep}, Full: true},
		protocol.TypeProgress:       protocol.Progress{Stage: "checking"},
		protocol.TypeResult:         protocol.ApplyResult{Report: rep},
	} {
		env, err := protocol.NewEnvelope("msg_late", typ, cmd, payload)
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range s.gw.handlers[typ] {
			if err := h(ctx, s.device, env); !errors.Is(err, context.Canceled) {
				t.Errorf("%s 应返回取消错误，否则网关会当作已处理: %v", typ, err)
			}
		}
	}
	for _, h := range s.gw.connect {
		if err := h(ctx, s.device, protocol.Hello{Instances: []protocol.InstanceReport{rep, extra}}); !errors.Is(err, context.Canceled) {
			t.Errorf("hello 应返回取消错误: %v", err)
		}
	}
	if now := s.get(s.frpc); !reflect.DeepEqual(now, before) || !slices.Equal(s.revisions(s.frpc), revisions) || len(s.orphans()) != 0 {
		t.Fatalf("取消之后仍写入了内容: %+v -> %+v", before, now)
	}
}
