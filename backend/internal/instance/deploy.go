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
)

// 渲染返回这两种错误码时表示在等待其他实例，条件满足后会继续下发，不算失败。
const (
	codeWaiting  = "waiting_dependency"
	codeOccupied = "port_occupied"
)

// content 是 config_revisions.content_enc 解密后的内容。
type content struct {
	Config          string `json:"config"`
	AuthToken       string `json:"auth_token"`
	AssetSHA256     string `json:"asset_sha256,omitempty"`
	Seq             int64  `json:"seq,omitempty"`
	PreviousVersion string `json:"previous_version,omitempty"`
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

// readyForDeploy 真实网关必须先完成握手对账。无握手的网关实现沿用 Online。
func (m *Module) readyForDeploy(nodeID string) bool {
	if g, ok := m.Gateway.(interface{ ReadyForDeploy(string) bool }); ok {
		return g.ReadyForDeploy(nodeID)
	}
	return m.Gateway.Online(nodeID)
}

func (m *Module) deployAll(ctx context.Context) error {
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
		if r.last.open() || (r.last.Reason == reasonUpgrade && r.last.Status == revSuperseded && r.control != "") || !m.readyForDeploy(r.NodeID) {
			continue
		}
		note, failed := "", false
		if err := m.deploy(ctx, r); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			e := apierr.From(err)
			note, failed = e.Message, e.Code != codeWaiting && e.Code != codeOccupied
			if note != r.note {
				m.Log.Warn("暂时不能下发", "instance", r.ID, "error", err)
			}
		}
		if note != r.note || failed != r.failed {
			// 其间又有新的改动时，这个结论属于旧的目标，不写入。
			res, err := m.DB.ExecContext(ctx, `UPDATE instances SET deploy_note = ?1, deploy_failed = ?2,
				deploy_result_at = CASE WHEN ?2 <> deploy_failed THEN MAX(COALESCE(deploy_result_at, 0), ?3) ELSE deploy_result_at END
				WHERE id = ?4 AND deploy_requested_at IS NOT NULL AND deploy_request = ?5`, note, failed, store.Millis(time.Now()), r.ID, r.request)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n > 0 {
				m.Bus.Publish(events.InstanceChanged, r.ID, nil)
			}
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
	asset, pin, err := m.resolveDeployment(ctx, r, n) // 解析器可能访问网络，不能放在写事务中
	if err != nil {
		return err
	}
	var created int64
	var cleared bool
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		created = 0
		cur, err := getRow(ctx, tx, r.ID)
		if err != nil {
			return err
		}
		// 网关登记新连接同样持有写事务；在这里复核，防止解析资产期间换连接。
		if !m.readyForDeploy(cur.NodeID) || !cur.requested || cur.Deleting || cur.last.open() || cur.DesiredVersion != asset.Version ||
			(cur.last.Reason == reasonUpgrade && cur.last.Status == revSuperseded && cur.control != "") {
			return nil // 情况已变化，下一轮再处理
		}
		if pin != "" {
			currentPin, err := m.currentPin(ctx, tx, cur)
			if err != nil || currentPin != pin || cur.AppliedRevision != r.AppliedRevision {
				return err // 上报在解析后变化，下轮重新按严格路径判定。
			}
		}
		out, err := m.renderers[cur.Kind].Render(ctx, tx, cur.ID)
		if err != nil {
			return err
		}
		digest := protocol.ConfigDigest(cur.Kind, asset.Version, out.Config, out.AuthToken)
		if cur.reason != reasonRedeploy && cur.reason != reasonResync && cur.Sync.applied(cur.last) && cur.last.Digest == digest {
			if _, err := tx.ExecContext(ctx, `UPDATE instances SET deploy_result_at = MAX(COALESCE(deploy_result_at, 0), ?) WHERE id = ?`, store.Millis(time.Now()), cur.ID); err != nil {
				return err
			}
			cleared = true
			return clearRequest(ctx, tx, cur.ID)
		}
		if err := m.awaitDependency(ctx, tx, cur, out); err != nil {
			return err
		}
		created, err = m.createRevision(ctx, tx, cur, asset, out, digest)
		return err
	})
	if err == nil {
		if created > 0 {
			m.publishRevision(r.ID, created, revPending)
		} else if cleared {
			m.Bus.Publish(events.InstanceChanged, r.ID, nil)
		}
	}
	return err
}

// applied 判断最新修订是否就是正在使用的。
func (s Sync) applied(last revision) bool {
	return last.Status == revApplied && last.Revision == s.AppliedRevision && s.AppliedRevision == s.LatestRevision
}

func (m *Module) createRevision(ctx context.Context, tx store.Querier, cur row, asset protocol.Asset, out Rendered, digest string) (int64, error) {
	rev, _, err := m.enqueueRevision(ctx, tx, cur, asset, out, digest, "")
	if err != nil {
		return 0, err
	}
	return rev, clearRequest(ctx, tx, cur.ID)
}

func (m *Module) enqueueRevision(ctx context.Context, tx store.Querier, cur row, asset protocol.Asset, out Rendered, digest, job string) (int64, string, error) {
	rev := cur.LatestRevision + 1
	seq, err := nextSeq(ctx, tx, cur.ID)
	if err != nil {
		return 0, "", err
	}
	data := content{Config: out.Config, AuthToken: out.AuthToken, AssetSHA256: asset.SHA256, Seq: seq}
	apply := protocol.InstanceApply{InstanceID: cur.ID, Seq: seq, Kind: cur.Kind, Revision: rev, Digest: digest,
		DesiredState: cur.DesiredState, Asset: asset, Config: out.Config, AuthToken: out.AuthToken}
	typ, reason, payload := protocol.TypeInstanceApply, cur.reason, any(apply)
	if job != "" {
		data.PreviousVersion = cur.DesiredVersion
		typ, reason, payload = protocol.TypeInstanceUpgrade, reasonUpgrade, protocol.InstanceUpgrade{JobID: job, Apply: apply}
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return 0, "", err
	}
	cmd, err := m.Gateway.Enqueue(ctx, tx, cur.NodeID, typ, payload)
	if err != nil {
		return 0, "", err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO config_revisions
		(instance_id, revision, content_enc, content_sha256, frp_version, reason, status, command_id, link_key, created_at)
		VALUES (?, ?, ?, ?, ?, ?, 'pending', ?, ?, ?)`,
		cur.ID, rev, m.Secrets.Seal(contentContext(cur.ID, rev), raw), digest, asset.Version, reason, cmd, out.LinkKey, store.Millis(time.Now()))
	if err != nil {
		return 0, "", err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE instances SET latest_revision = ? WHERE id = ?`, rev, cur.ID); err != nil {
		return 0, "", err
	}
	return rev, cmd, prune(ctx, tx, cur.ID, cur.AppliedRevision)
}

func clearRequest(ctx context.Context, q store.Querier, id string) error {
	_, err := q.ExecContext(ctx, `UPDATE instances SET deploy_requested_at = NULL, deploy_reason = '', deploy_note = '', deploy_failed = 0 WHERE id = ?`, id)
	return err
}

// awaitDependency 在连接方式与正在使用的不同时，要求依赖的实例已用最新配置运行。首次下发也一样。
// 否则 frpc 会先于 frps 切换，登录失败后回滚到旧 token；或者在 frps 停用时显示为已生效，实际并未连上。
func (m *Module) awaitDependency(ctx context.Context, q store.Querier, cur row, out Rendered) error {
	if out.DependsOn == "" {
		return nil
	}
	if cur.AppliedRevision != 0 {
		var key string
		err := q.QueryRowContext(ctx, `SELECT link_key FROM config_revisions WHERE instance_id = ? AND revision = ?`, cur.ID, cur.AppliedRevision).Scan(&key)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && key == out.LinkKey {
			return nil
		}
	}
	dep, err := getRow(ctx, q, out.DependsOn)
	if err != nil {
		return err
	}
	if dep.Sync.Status == "synced" && dep.ActualState == string(protocol.StateRunning) {
		return nil
	}
	return apierr.Conflict(codeWaiting, fmt.Sprintf("等待“%s”的最新配置生效并运行后再下发", dep.Name))
}

func (m *Module) RunningConfig(ctx context.Context, q store.Querier, id string) (string, error) {
	r, err := getRow(ctx, q, id)
	if err != nil || r.AppliedRevision == 0 || r.ActualState == string(protocol.StateStopped) {
		return "", err
	}
	c, err := m.revisionContent(ctx, q, id, r.AppliedRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return c.Config, err
}

func (m *Module) revisionContent(ctx context.Context, q store.Querier, id string, rev int64) (c content, err error) {
	var sealed []byte
	if err := q.QueryRowContext(ctx, `SELECT content_enc FROM config_revisions WHERE instance_id = ? AND revision = ?`, id, rev).Scan(&sealed); err != nil {
		return c, err
	}
	raw, err := m.Secrets.Open(contentContext(id, rev), sealed)
	if err != nil {
		return c, err
	}
	return c, json.Unmarshal(raw, &c)
}

func (r row) canReuseAsset() bool {
	return !r.restored && r.control == "" && r.DesiredState == protocol.DesiredRunning &&
		r.ActualState == string(protocol.StateRunning) && r.ActualVersion == r.DesiredVersion && r.AppliedRevision > 0
}

// resolve 取得下载地址与官方校验值。版本管理尚未实现时，使用内置的基准版本。
func (m *Module) resolve(ctx context.Context, version string, n node.Node) (protocol.Asset, error) {
	if n.OS == "" || n.Arch == "" {
		return protocol.Asset{}, apierr.Conflict("node_unknown", "尚不清楚该节点的系统类型")
	}
	var a protocol.Asset
	err := error(apierr.NotImplemented("release.resolve"))
	if m.assets != nil {
		a, err = m.assets.Resolve(ctx, version, n.OS, n.Arch)
	}
	if err == nil || apierr.From(err).Status != http.StatusNotImplemented {
		return a, err
	}
	if a, ok := frpbin.Baseline(version, n.OS, n.Arch); ok {
		return a, nil
	}
	return a, apierr.Conflict("asset_unavailable", fmt.Sprintf("没有 frp %s 在 %s/%s 上的官方校验值", version, n.OS, n.Arch))
}

// supersede 放弃进行中的修订，按当前的目标重新协调：正在删除则由移除命令处理，否则重新登记下发。
func (m *Module) supersede(ctx context.Context, tx store.Querier, r row) error {
	if _, err := setRevision(ctx, tx, r.ID, r.last.Revision, revSuperseded, "", ""); err != nil || r.Deleting {
		return err
	}
	return m.RequestDeploy(ctx, tx, r.ID, reasonResync)
}

func (m *Module) publishRevision(instanceID string, rev int64, status string) {
	if status != revApplying && status != revPending {
		m.forgetStage(instanceID, rev)
	} else if status == revPending {
		m.forgetStage(instanceID, rev-1)
	}
	m.Bus.Publish(events.RevisionChanged, instanceID, map[string]any{"revision": rev, "status": status})
	m.Bus.Publish(events.InstanceChanged, instanceID, nil)
}
