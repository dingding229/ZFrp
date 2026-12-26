package instance

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const reasonUpgrade = "instance.upgrade"

type upgradeAssets interface {
	ResolveUpgrade(context.Context, store.Querier, string, string, string) (protocol.Asset, error)
}

type currentAssets interface {
	ResolveForCurrent(context.Context, string, string, string) (protocol.Asset, error)
}

func (m *Module) CheckUpgrade(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, ok := m.assets.(upgradeAssets); !ok || !m.atomicUpgrade {
		return apierr.NotImplemented("instance.upgrade")
	}
	return nil
}

func (m *Module) Upgrade(ctx context.Context, q store.Querier, job, iid, version string) (string, error) {
	if err := m.CheckUpgrade(ctx); err != nil {
		return "", err
	}
	if job == "" {
		return "", errors.New("升级任务 ID 不能为空")
	}
	r, err := getRow(ctx, q, iid)
	if err != nil {
		return "", err
	}
	if r.Deleting {
		return "", apierr.Conflict("instance_deleting", "实例正在移除")
	}
	if !m.readyForDeploy(r.NodeID) {
		return "", apierr.Conflict("node_offline", "节点已离线")
	}
	if r.last.open() || r.control != "" || r.AppliedRevision == 0 || r.ActualVersion != r.DesiredVersion ||
		(r.ActualState != string(protocol.StateRunning) && r.ActualState != string(protocol.StateStopped)) {
		return "", apierr.Conflict(codeWaiting, "等待已下发的操作结束且实例状态明确")
	}
	var nodeBusy bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM node_commands WHERE node_id=? AND type='instance.upgrade' AND status IN ('pending','sent') AND expires_at>?)`, r.NodeID, store.Millis(time.Now())).Scan(&nodeBusy); err != nil {
		return "", err
	}
	if nodeBusy {
		return "", apierr.Conflict(codeWaiting, "等待节点上的前一项升级")
	}
	var os, arch, caps string
	if err := q.QueryRowContext(ctx, "SELECT os,arch,capabilities FROM nodes WHERE id=?", r.NodeID).Scan(&os, &arch, &caps); err != nil {
		return "", err
	}
	var capabilities []string
	if json.Unmarshal([]byte(caps), &capabilities) != nil || !slices.Contains(capabilities, protocol.CapUpgrade) {
		return "", apierr.Conflict("upgrade_unsupported", "节点不支持升级")
	}
	var sourceVersion, linkKey string
	if err := q.QueryRowContext(ctx, "SELECT frp_version,link_key FROM config_revisions WHERE instance_id=? AND revision=?", iid, r.AppliedRevision).Scan(&sourceVersion, &linkKey); err != nil {
		return "", err
	}
	if sourceVersion != r.ActualVersion {
		return "", apierr.Conflict(codeWaiting, "等待设备确认当前配置")
	}
	c, err := m.revisionContent(ctx, q, iid, r.AppliedRevision)
	if err != nil {
		return "", err
	}
	a, err := m.assets.(upgradeAssets).ResolveUpgrade(ctx, q, version, os, arch)
	if err != nil {
		return "", err
	}
	if a.Version != version || !validAssetPin(a.SHA256) {
		return "", apierr.Conflict("asset_unavailable", "升级资产无可信校验值")
	}
	_, cmd, err := m.enqueueRevision(ctx, q, r, a, Rendered{Config: c.Config, AuthToken: c.AuthToken, LinkKey: linkKey},
		protocol.ConfigDigest(r.Kind, version, c.Config, c.AuthToken), job)
	return cmd, err
}

func validAssetPin(pin string) bool {
	raw, err := hex.DecodeString(pin)
	return err == nil && len(raw) == 32 && strings.ToLower(pin) == pin
}

// currentPin 只接受设备已证明正在运行的修订。历史修订无 SHA 时不能走隔离例外。
func (m *Module) currentPin(ctx context.Context, q store.Querier, r row) (string, error) {
	if !r.canReuseAsset() {
		return "", nil
	}
	var ver string
	err := q.QueryRowContext(ctx, "SELECT frp_version FROM config_revisions WHERE instance_id=? AND revision=? AND status='applied'", r.ID, r.AppliedRevision).Scan(&ver)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && ver != r.ActualVersion) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	c, err := m.revisionContent(ctx, q, r.ID, r.AppliedRevision)
	if err != nil || !validAssetPin(c.AssetSHA256) {
		return "", err
	}
	return c.AssetSHA256, nil
}

func (m *Module) resolveDeployment(ctx context.Context, r row, n node.Node) (protocol.Asset, string, error) {
	if a, ok := m.assets.(currentAssets); ok && n.OS != "" && n.Arch != "" {
		pin, err := m.currentPin(ctx, m.DB, r)
		if err != nil {
			return protocol.Asset{}, "", err
		}
		if pin != "" {
			asset, err := a.ResolveForCurrent(ctx, r.DesiredVersion, n.OS, n.Arch)
			if err == nil && asset.Version == r.DesiredVersion && asset.SHA256 == pin {
				return asset, pin, nil
			}
			if err != nil && apierr.From(err).Status >= 500 && apierr.From(err).Status != http.StatusNotImplemented {
				return protocol.Asset{}, "", err
			}
		}
	}
	asset, err := m.resolve(ctx, r.DesiredVersion, n)
	return asset, "", err
}

// onUpgradeResult 由节点网关在完成命令的同一事务内、校验有效连接后调用。
func (m *Module) onUpgradeResult(ctx context.Context, q store.Querier, nodeID string, e protocol.Envelope) (func(), error) {
	r, found, err := m.byCommand(ctx, q, nodeID, e.ReplyTo)
	if err != nil || !found || r.last.CommandID != e.ReplyTo || r.last.Reason != reasonUpgrade || !r.last.open() {
		return nil, err
	}
	c := change{instances: map[string]bool{r.ID: true}}
	result, decodeErr := protocol.Decode[protocol.ApplyResult](e)
	rep := result.Report
	hasReport := decodeErr == nil && rep.InstanceID == r.ID
	if e.Error == nil {
		cfg, err := m.revisionContent(ctx, q, r.ID, r.last.Revision)
		if err != nil {
			return nil, err
		}
		var target string
		if err := q.QueryRowContext(ctx, "SELECT frp_version FROM config_revisions WHERE instance_id=? AND revision=?", r.ID, r.last.Revision).Scan(&target); err != nil {
			return nil, err
		}
		if !hasReport || rep.Kind != r.Kind || rep.FRPVersion != target || rep.AppliedRevision != r.last.Revision ||
			rep.AppliedDigest != r.last.Digest || rep.HighestSeq != cfg.Seq ||
			!committedUpgradeState(rep.State) || !validAssetPin(cfg.AssetSHA256) {
			return nil, errors.New("升级成功结果与已登记的目标不一致")
		}
		if !r.Deleting && r.DesiredVersion == cfg.PreviousVersion && r.LatestRevision == r.last.Revision && rep.HighestSeq >= r.observed {
			if _, err := q.ExecContext(ctx, "UPDATE instances SET desired_version=?,applied_revision=? WHERE id=?", target, rep.AppliedRevision, r.ID); err != nil {
				return nil, err
			}
			r.DesiredVersion, r.AppliedRevision = target, rep.AppliedRevision
		}
		err = m.setRevision(ctx, q, &c, r, revApplied, "", "")
	} else {
		state := revFailed
		switch e.Error.Code {
		case protocol.ErrRolledBack, protocol.ErrInterrupted:
			state = revRolledBack
		case protocol.ErrExpired, protocol.ErrStaleRevision:
			state = revSuperseded
		}
		err = m.setRevision(ctx, q, &c, r, state, e.Error.Code, e.Error.Message)
	}
	if err != nil {
		return nil, err
	}
	if !r.Deleting && e.Error != nil && e.Error.Code == protocol.ErrExpired && r.AppliedRevision == r.last.Revision && committedUpgradeState(protocol.State(r.ActualState)) {
		// 活跃上报可能先于过期结果到达：已核对过修订摘要及版本，仍可采用该状态。
		observed := protocol.InstanceReport{InstanceID: r.ID, Kind: r.Kind, State: protocol.State(r.ActualState), FRPVersion: r.ActualVersion,
			AppliedRevision: r.AppliedRevision, AppliedDigest: r.last.Digest, HighestSeq: r.observed}
		if err := m.adoptLateUpgrade(ctx, q, &c, &r, observed); err != nil {
			return nil, err
		}
	}
	// If an expiry races a running agent, sequence a harmless start/stop after the
	// upgrade before creating any new ordinary config from the old version. The
	// control result gives a fresh applied-revision proof even if status was delayed.
	if !r.Deleting && e.Error != nil && e.Error.Code == protocol.ErrExpired && r.control == "" {
		cfg, err := m.revisionContent(ctx, q, r.ID, r.last.Revision)
		if err != nil {
			return nil, err
		}
		if r.DesiredVersion == cfg.PreviousVersion && r.LatestRevision == r.last.Revision && r.observed <= cfg.Seq {
			action := protocol.ActionStart
			if r.DesiredState == protocol.DesiredStopped {
				action = protocol.ActionStop
			}
			if err := m.sendControl(ctx, q, r.NodeID, r.ID, action); err != nil {
				return nil, err
			}
		}
	}
	if hasReport && !r.Deleting {
		r, err = getRow(ctx, q, r.ID)
		if err == nil {
			err = m.report(ctx, q, &c, r, rep, false, fromResult)
		}
	}
	if err != nil {
		return nil, err
	}
	if e.Error != nil && r.Kind == protocol.KindFRPS {
		if err := m.resumeServerDependencies(ctx, q, r.ID); err != nil {
			return nil, err
		}
	}
	return func() { m.publishChanges(ctx, &c) }, nil
}

// adoptLateUpgrade 只从当前连接的真实生效上报采信过期后的切换；结果回放不参与，任务终态不变。
func (m *Module) adoptLateUpgrade(ctx context.Context, q store.Querier, c *change, r *row, rep protocol.InstanceReport) error {
	if rep.Kind != r.Kind || !committedUpgradeState(rep.State) || rep.AppliedRevision <= 0 || rep.FRPVersion == r.DesiredVersion {
		return nil
	}
	var digest, target, command string
	err := q.QueryRowContext(ctx, `SELECT r.content_sha256,r.frp_version,r.command_id FROM config_revisions r
   LEFT JOIN node_commands n ON n.id=r.command_id AND n.node_id=? AND n.type='instance.upgrade'
   WHERE r.instance_id=? AND r.revision=? AND r.reason=? AND r.error_code<>'restored'
   AND (r.error_code='expired' OR (n.status='expired' AND n.error_code='expired'))
   AND NOT EXISTS (SELECT 1 FROM config_revisions newer WHERE newer.instance_id=r.instance_id AND newer.reason=r.reason AND newer.revision>r.revision)`, r.NodeID, r.ID, rep.AppliedRevision, reasonUpgrade).Scan(&digest, &target, &command)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || digest != rep.AppliedDigest || target != rep.FRPVersion {
		return err
	}
	cfg, err := m.revisionContent(ctx, q, r.ID, rep.AppliedRevision)
	if err != nil || !validAssetPin(cfg.AssetSHA256) || cfg.Seq <= 0 || rep.HighestSeq < cfg.Seq || cfg.PreviousVersion != r.DesiredVersion {
		return err
	}
	now := store.Millis(time.Now())
	if _, err := q.ExecContext(ctx, "UPDATE instances SET desired_version=? WHERE id=?", target, r.ID); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, "UPDATE config_revisions SET status='applied',error_code='',error_message='',finished_at=? WHERE instance_id=? AND revision=?", now, r.ID, rep.AppliedRevision); err != nil {
		return err
	}
	e := node.Event{ID: "evt_upgrade_" + command, NodeID: r.NodeID, InstanceID: &r.ID,
		Level: protocol.LevelWarning, Type: "instance.upgrade_observed", Message: "升级命令已过期，按设备确认的生效版本更新期望版本", OccurredAt: store.FromMillis(now)}
	if err := q.QueryRowContext(ctx, "SELECT name FROM nodes WHERE id=?", r.NodeID).Scan(&e.NodeName); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `INSERT INTO node_events(id,node_id,instance_id,level,type,message,detail,occurred_at,created_at)
 VALUES(?,?,?,?,?,?,'{}',?,?)`, e.ID, e.NodeID, r.ID, e.Level, e.Type, e.Message, now, now); err != nil {
		return err
	}
	c.committedEvents = append(c.committedEvents, e)
	r.DesiredVersion = target
	c.instances[r.ID] = true
	c.revisions = append(c.revisions, revisionChange{r.ID, rep.AppliedRevision, revApplied})
	return nil
}

// A replay after agent startup can report a different process state from the
// original result. The durable revision, digest, version and command sequence
// identify the applied configuration independently of the process state.
func committedUpgradeState(state protocol.State) bool {
	switch state {
	case protocol.StateRunning, protocol.StateStopped, protocol.StateStarting, protocol.StateFailed:
		return true
	default:
		return false
	}
}

// A failed upgrade must not leave a healthy old frps permanently unsynced.
// Request one ordinary deployment; that revision replaces the upgrade as the
// latest one and therefore cannot schedule another dependency retry.
func (m *Module) resumeServerDependencies(ctx context.Context, q store.Querier, id string) error {
	r, err := getRow(ctx, q, id)
	if err != nil {
		return err
	}
	if r.Kind != protocol.KindFRPS || r.Deleting || r.requested || r.last.Reason != reasonUpgrade ||
		(r.last.Status != revFailed && r.last.Status != revRolledBack && r.last.Status != revSuperseded) ||
		r.DesiredState != protocol.DesiredRunning || r.ActualState != string(protocol.StateRunning) || r.ActualVersion != r.DesiredVersion ||
		r.AppliedRevision <= 0 || r.AppliedRevision >= r.last.Revision {
		return nil
	}
	var known bool
	if err := q.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM config_revisions WHERE instance_id=? AND revision=? AND status='applied' AND frp_version=?)", id, r.AppliedRevision, r.DesiredVersion).Scan(&known); err != nil || !known {
		return err
	}
	return m.RequestDeploy(ctx, q, id, reasonReconcile)
}
