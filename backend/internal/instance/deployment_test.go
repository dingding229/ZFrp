package instance_test

import (
	"context"
	"net"
	"sync/atomic"
	"testing"

	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin/frptest"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/instance"
)

// flakyAsset 可以随时变为取不到安装包。
type flakyAsset struct {
	instance.AssetResolver
	down atomic.Bool
}

func (a *flakyAsset) Resolve(ctx context.Context, version, os, arch string) (protocol.Asset, error) {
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
