package instance

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const (
	mergeWindow = 300 * time.Millisecond // 合并短时间内的多次改动
	sweepEvery  = 5 * time.Second
	lostAfter   = 3 * time.Minute // 节点在线却一直没有接收下发，视为命令已丢失
)

// content 是 config_revisions.content_enc 解密后的内容。
type content struct {
	Config    string `json:"config"`
	AuthToken string `json:"auth_token"`
}

func contentContext(instanceID string, rev int64) string {
	return fmt.Sprintf("config_revisions.content:%s:%d", instanceID, rev)
}

func (m *Module) poke() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// Run 把登记的改动生成修订并下发。
//
// 每个实例同一时间只有一个进行中的修订，其间的改动在它结束后合并成下一个；
// 节点离线时不生成修订，重连后只下发最新内容。
func (m *Module) Run(ctx context.Context) error {
	tick := time.NewTicker(sweepEvery)
	defer tick.Stop()
	for {
		if err := m.deployAll(ctx); err != nil && ctx.Err() == nil {
			m.Log.Error("处理下发失败", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		case <-m.wake:
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(mergeWindow):
			}
		}
	}
}

func (m *Module) deployAll(ctx context.Context) error {
	if err := m.recoverLost(ctx); err != nil {
		return err
	}
	// 唤醒可能早于调用方提交。写事务要等对方提交后才能开始，因此在写事务中读取不会漏掉。
	var pending []row
	err := m.DB.Tx(ctx, func(tx *sql.Tx) (err error) {
		pending, err = queryRows(ctx, tx, "WHERE i.deploy_requested_at IS NOT NULL AND i.deleting_at IS NULL ORDER BY i.kind DESC, i.deploy_requested_at")
		return err
	})
	if err != nil {
		return err
	}
	for _, r := range pending { // frps 在前，frpc 可能要等它
		if r.last.open() || !m.Gateway.Online(r.NodeID) {
			continue
		}
		note := ""
		if err := m.deploy(ctx, r); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			e := apierr.From(err)
			note = e.Message
			if note != r.note {
				m.Log.Warn("暂时不能下发", "instance", r.ID, "error", err)
			}
		}
		if note != r.note {
			if _, err := m.DB.ExecContext(ctx, `UPDATE instances SET deploy_note = ? WHERE id = ? AND deploy_requested_at IS NOT NULL`, note, r.ID); err != nil {
				return err
			}
			m.Bus.Publish(events.InstanceChanged, r.ID, nil)
		}
	}
	return nil
}

// deploy 渲染并创建一个修订。返回错误时登记保留，之后重试。
func (m *Module) deploy(ctx context.Context, r row) error {
	n, err := m.Nodes.Get(ctx, r.NodeID)
	if err != nil {
		return err
	}
	if !slices.Contains(n.Capabilities, string(r.Kind)) {
		return apierr.Conflict("unsupported", "该节点的 agent 不支持运行 "+string(r.Kind))
	}
	asset, err := m.resolve(ctx, r.DesiredVersion, n) // 可能访问网络，不能放在事务中
	if err != nil {
		return err
	}
	var created int64
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		created = 0
		cur, err := getRow(ctx, tx, r.ID)
		if err != nil {
			return err
		}
		if !cur.requested || cur.Deleting || cur.last.open() || cur.DesiredVersion != asset.Version {
			return nil // 情况已变化，下一轮再处理
		}
		out, err := m.renderers[cur.Kind].Render(ctx, tx, cur.ID)
		if err != nil {
			return err
		}
		digest := protocol.ConfigDigest(cur.Kind, asset.Version, out.Config, out.AuthToken)
		if cur.reason != reasonRedeploy && cur.Sync.applied(cur.last) && cur.last.Digest == digest {
			return clearRequest(ctx, tx, cur.ID)
		}
		if err := m.awaitDependency(ctx, tx, cur, out); err != nil {
			return err
		}
		created, err = m.createRevision(ctx, tx, cur, asset, out, digest)
		return err
	})
	if err == nil && created > 0 {
		m.publishRevision(r.ID, created, revPending)
	}
	return err
}

// applied 判断最新修订是否就是正在使用的。
func (s Sync) applied(last revision) bool {
	return last.Status == revApplied && last.Revision == s.AppliedRevision && s.AppliedRevision == s.LatestRevision
}

func (m *Module) createRevision(ctx context.Context, tx store.Querier, cur row, asset protocol.Asset, out Rendered, digest string) (int64, error) {
	rev := cur.LatestRevision + 1
	raw, err := json.Marshal(content{Config: out.Config, AuthToken: out.AuthToken})
	if err != nil {
		return 0, err
	}
	cmd, err := m.Gateway.Enqueue(ctx, tx, cur.NodeID, protocol.TypeInstanceApply, protocol.InstanceApply{
		InstanceID: cur.ID, Kind: cur.Kind, Revision: rev, Digest: digest, DesiredState: cur.DesiredState,
		Asset: asset, Config: out.Config, AuthToken: out.AuthToken,
	})
	if err != nil {
		return 0, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO config_revisions
		(instance_id, revision, content_enc, content_sha256, frp_version, reason, status, command_id, link_key, created_at)
		VALUES (?, ?, ?, ?, ?, ?, 'pending', ?, ?, ?)`,
		cur.ID, rev, m.Secrets.Seal(contentContext(cur.ID, rev), raw), digest, asset.Version, cur.reason, cmd, out.LinkKey, store.Millis(time.Now()))
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE instances SET latest_revision = ? WHERE id = ?`, rev, cur.ID); err != nil {
		return 0, err
	}
	return rev, errors.Join(clearRequest(ctx, tx, cur.ID), prune(ctx, tx, cur.ID, cur.AppliedRevision))
}

func clearRequest(ctx context.Context, q store.Querier, id string) error {
	_, err := q.ExecContext(ctx, `UPDATE instances SET deploy_requested_at = NULL, deploy_reason = '', deploy_note = '' WHERE id = ?`, id)
	return err
}

// awaitDependency 在连接方式有变化时，要求依赖的实例已生效并在运行。
// 否则 frpc 会先于 frps 切换，登录失败后回滚到旧 token，等 frps 切换完就再也连不上。
func (m *Module) awaitDependency(ctx context.Context, q store.Querier, cur row, out Rendered) error {
	if out.DependsOn == "" || cur.AppliedRevision == 0 {
		return nil
	}
	var key string
	err := q.QueryRowContext(ctx, `SELECT link_key FROM config_revisions WHERE instance_id = ? AND revision = ?`, cur.ID, cur.AppliedRevision).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && key == out.LinkKey) {
		return nil
	}
	if err != nil {
		return err
	}
	dep, err := getRow(ctx, q, out.DependsOn)
	if err != nil {
		return err
	}
	if dep.Sync.Status == "synced" && dep.ActualState == string(protocol.StateRunning) {
		return nil
	}
	return apierr.Conflict("waiting_dependency", fmt.Sprintf("连接参数有变化，等待“%s”的新配置生效并运行后再下发", dep.Name))
}

// resolve 取得下载地址与官方校验值。版本管理尚未实现时，使用内置的基准版本。
func (m *Module) resolve(ctx context.Context, version string, n node.Node) (protocol.Asset, error) {
	if n.OS == "" || n.Arch == "" {
		return protocol.Asset{}, apierr.Conflict("node_unknown", "尚不清楚该节点的系统类型")
	}
	a, err := m.assets.Resolve(ctx, version, n.OS, n.Arch)
	if err == nil || apierr.From(err).Status != http.StatusNotImplemented {
		return a, err
	}
	if a, ok := frpbin.Baseline(version, n.OS, n.Arch); ok {
		return a, nil
	}
	return a, apierr.Conflict("asset_unavailable", fmt.Sprintf("没有 frp %s 在 %s/%s 上的官方校验值", version, n.OS, n.Arch))
}

// recoverLost 处理节点始终没有接收的下发，例如命令已过期。agent 接收后会上报更大的
// highest_revision，修订随之变为 applying，不会走到这里。
func (m *Module) recoverLost(ctx context.Context) error {
	rows, err := queryRows(ctx, m.DB, "WHERE r.status = 'pending' AND i.deleting_at IS NULL")
	if err != nil {
		return err
	}
	for _, r := range rows {
		m.mu.Lock()
		since, ok := m.connected[r.NodeID]
		m.mu.Unlock()
		if !ok || !m.Gateway.Online(r.NodeID) || time.Since(since) < lostAfter || time.Since(r.last.CreatedAt) < lostAfter {
			continue
		}
		m.Log.Warn("下发命令没有被接收，重新生成", "instance", r.ID, "revision", r.last.Revision)
		if err := m.DB.Tx(ctx, func(tx *sql.Tx) error { return m.supersede(ctx, tx, r) }); err != nil {
			return err
		}
	}
	return nil
}

// supersede 放弃进行中的修订并重新登记。
func (m *Module) supersede(ctx context.Context, tx store.Querier, r row) error {
	if _, err := setRevision(ctx, tx, r.ID, r.last.Revision, revSuperseded, "", ""); err != nil {
		return err
	}
	return m.RequestDeploy(ctx, tx, r.ID, "instance.reconcile")
}

func (m *Module) publishRevision(instanceID string, rev int64, status string) {
	m.Bus.Publish(events.RevisionChanged, instanceID, map[string]any{"revision": rev, "status": status})
	m.Bus.Publish(events.InstanceChanged, instanceID, nil)
}
