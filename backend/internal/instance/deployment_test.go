package instance_test

import (
	"context"
	"net"
	"sync/atomic"
	"testing"

	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin/frptest"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/instance"
)

// flakyAsset 可以随时变为取不到安装包。
type flakyAsset struct {
	instance.AssetResolver
	down atomic.Bool
	hook atomic.Pointer[func() error]
}

func (a *flakyAsset) Resolve(ctx context.Context, version, os, arch string) (protocol.Asset, error) {
	if f := a.hook.Load(); f != nil {
		if err := (*f)(); err != nil {
			return protocol.Asset{}, err
		}
	}
	if a.down.Load() {
		return protocol.Asset{}, apierr.Conflict("asset_unavailable", "取不到安装包")
	}
	return a.AssetResolver.Resolve(ctx, version, os, arch)
}

func (p *panel) deployment(id string) instance.DeploymentStatus {
	p.t.Helper()
	list, err := p.inst.LatestDeployments(p.t.Context())
	if err != nil {
		p.t.Fatal(err)
	}
	for _, d := range list {
		if d.InstanceID == id {
			return d
		}
	}
	p.t.Fatalf("缺少实例 %s: %+v", id, list)
	return instance.DeploymentStatus{}
}

func (p *panel) waitDeployment(id string, state instance.DeploymentState, rev int64) instance.DeploymentStatus {
	p.t.Helper()
	frptest.Eventually(p.t, "下发结果 "+string(state), func() bool {
		d := p.deployment(id)
		return d.State == state && d.Revision == rev
	})
	return p.deployment(id)
}

func TestLatestDeployments(t *testing.T) {
	t.Parallel()
	assets := &flakyAsset{AssetResolver: fixedAsset(frptest.Asset(t))}
	p := newPanel(t, assets)
	node := p.gw.add("公网", "frps")
	body := obj{"node_id": node, "name": "主服务器", "public_host": "127.0.0.1", "bind_addr": "127.0.0.1", "bind_port": frptest.Port(t), "auth_token": fullToken}
	id := p.call("POST", "/frps", body, 201)["id"].(string)
	if d := p.waitDeployment(id, instance.DeploymentPending, 1); d.At.IsZero() || d.NodeID != node || d.Name != "主服务器" || d.Kind != protocol.KindFRPS {
		t.Fatalf("设备离线时应为进行中: %+v", d)
	}

	// 从未生成过修订就失败，恢复后使用同一个修订号。
	assets.down.Store(true)
	p.gw.start(node)
	failed := p.waitDeployment(id, instance.DeploymentFailed, 1)
	if len(p.revisions(id)) != 0 {
		t.Fatal("取不到安装包时不应生成修订")
	}
	assets.down.Store(false)
	p.call("POST", "/instances/"+id+"/redeploy", nil, 202)
	if ok := p.waitDeployment(id, instance.DeploymentSucceeded, 1); ok.At.Before(failed.At) {
		t.Fatalf("成功的时间早于之前的失败: %v < %v", ok.At, failed.At)
	}

	// 渲染失败也没有修订。
	p.exec(`UPDATE frps_servers SET auth_token_enc = x'00' WHERE id = ?`, id)
	p.call("POST", "/instances/"+id+"/redeploy", nil, 202)
	p.waitDeployment(id, instance.DeploymentFailed, 2)
	p.call("POST", "/frps/"+id+"/rotate-token", obj{"auth_token": fullToken}, 202)
	p.waitDeployment(id, instance.DeploymentSucceeded, 2)

	// 失败后内容又与正在使用的相同：不生成修订，但结果的时间要更新，告警才能据此恢复。
	assets.down.Store(true)
	p.exec(`UPDATE instances SET deploy_requested_at = 1, deploy_reason = 'instance.reconcile' WHERE id = ?`, id)
	failed = p.waitDeployment(id, instance.DeploymentFailed, 3)
	assets.down.Store(false)
	if ok := p.waitDeployment(id, instance.DeploymentSucceeded, 2); ok.At.Before(failed.At) {
		t.Fatalf("撤回失败的改动后，成功的时间早于失败: %v < %v", ok.At, failed.At)
	}

	// 设备拒绝并恢复到上一份配置，也是失败。
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	p.call("PATCH", "/frps/"+id, obj{"bind_port": busy.Addr().(*net.TCPAddr).Port}, 200)
	p.waitDeployment(id, instance.DeploymentFailed, 3)
}

// 失败之后转为等待其他实例：不再算失败，时间也不能回到登记时。
func TestDeploymentTimeNeverGoesBack(t *testing.T) {
	t.Parallel()
	assets := &flakyAsset{AssetResolver: fixedAsset(frptest.Asset(t))}
	s := newSiteWith(t, assets)
	s.call("POST", "/instances/"+s.frps+"/control", obj{"action": "stop"}, 202)
	frptest.Eventually(t, "frps 停止", func() bool { return s.get(s.frps).ActualState == "stopped" })
	rev := s.get(s.frpc).LatestRevision + 1
	assets.down.Store(true)
	s.call("POST", "/frps/"+s.frps+"/rotate-token", obj{}, 202)
	failed := s.waitDeployment(s.frpc, instance.DeploymentFailed, rev)
	assets.down.Store(false)
	waiting := s.waitDeployment(s.frpc, instance.DeploymentPending, rev)
	if waiting.At.Before(failed.At) {
		t.Fatalf("转为等待后时间倒退: %v < %v", waiting.At, failed.At)
	}
	s.call("POST", "/instances/"+s.frps+"/control", obj{"action": "start"}, 202)
	if done := s.waitDeployment(s.frpc, instance.DeploymentSucceeded, rev); done.At.Before(waiting.At) {
		t.Fatalf("成功的时间早于等待: %v < %v", done.At, waiting.At)
	}
}

// 处理期间又有新的改动：旧目标的失败不能记到新目标上。
func TestOutdatedFailureIsDropped(t *testing.T) {
	t.Parallel()
	assets := &flakyAsset{AssetResolver: fixedAsset(frptest.Asset(t))}
	p := newPanel(t, assets)
	node := p.gw.add("公网", "frps")
	id := p.call("POST", "/frps", obj{"node_id": node, "name": "主服务器", "public_host": "127.0.0.1", "bind_addr": "127.0.0.1",
		"bind_port": frptest.Port(t), "auth_token": fullToken}, 201)["id"].(string)
	p.gw.start(node)
	p.waitDeployment(id, instance.DeploymentSucceeded, 1)

	entered, result := make(chan struct{}), make(chan error)
	hook := func() error { entered <- struct{}{}; return <-result }
	assets.hook.Store(&hook)
	p.call("POST", "/instances/"+id+"/redeploy", nil, 202)
	<-entered
	p.call("POST", "/instances/"+id+"/redeploy", nil, 202)
	sub := p.inst.Bus.Subscribe(16)
	defer sub.Close()
	result <- apierr.Conflict("asset_unavailable", "旧目标的失败")
	<-entered // 已在处理新的登记，上一轮的结论写入完毕
	d, sync := p.deployment(id), p.get(id).Sync
	for len(sub.C) > 0 {
		if e := <-sub.C; e.Topic == events.InstanceChanged && e.EntityID == id {
			t.Error("旧目标的失败没有写入数据库，不应通知实例发生变化")
		}
	}
	assets.hook.Store(nil)
	result <- nil
	if d.State != instance.DeploymentPending || sync.Error != "" {
		t.Fatalf("旧目标的失败覆盖了新目标: %+v %+v", d, sync)
	}
	p.waitDeployment(id, instance.DeploymentSucceeded, 2)
}

func TestWithdrawWaitingDeploymentPublishesChange(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.call("POST", "/instances/"+s.frps+"/control", obj{"action": "stop"}, 202)
	frptest.Eventually(t, "frps 停止", func() bool { return s.get(s.frps).ActualState == "stopped" })
	before := s.get(s.frpc).LatestRevision
	sub := s.inst.Bus.Subscribe(32)
	defer sub.Close()
	s.call("POST", "/frps/"+s.frps+"/rotate-token", obj{}, 202)
	frptest.Eventually(t, "收到 frpc 等待 frps 的通知", func() bool {
		for len(sub.C) > 0 {
			e := <-sub.C
			if e.Topic == events.InstanceChanged && e.EntityID == s.frpc {
				i := s.get(s.frpc)
				if i.Sync.Status == "pending" && i.Sync.Error != "" {
					return true
				}
			}
		}
		return false
	})
	s.call("POST", "/frps/"+s.frps+"/rotate-token", obj{"auth_token": fullToken}, 202)
	frptest.Eventually(t, "撤回后通知客户端刷新已同步状态", func() bool {
		for len(sub.C) > 0 {
			e := <-sub.C
			if e.Topic == events.InstanceChanged && e.EntityID == s.frpc && s.get(s.frpc).Sync.Status == "synced" {
				return true
			}
		}
		return false
	})
	if got := s.get(s.frpc).LatestRevision; got != before {
		t.Fatalf("撤回不应生成新修订: %d -> %d", before, got)
	}
}
