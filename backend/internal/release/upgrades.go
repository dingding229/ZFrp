package release

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/id"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const activeItem = `('pending','downloading','verifying','switching','checking')`

var stageRank = map[string]int{"pending": 1, "downloading": 2, "verifying": 3, "switching": 4, "checking": 5}
var safeErrorCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

type upgradeRequest struct {
	Version       string   `json:"version"`
	InstanceIDs   []string `json:"instance_ids"`
	AllowUntested bool     `json:"allow_untested"`
}

type upgradeJob struct {
	ID            string        `json:"id"`
	TargetVersion string        `json:"target_version"`
	Status        string        `json:"status"`
	Items         []upgradeItem `json:"items"`
	CreatedAt     time.Time     `json:"created_at"`
	FinishedAt    *time.Time    `json:"finished_at"`
}

type upgradeItem struct {
	InstanceID   string `json:"instance_id"`
	InstanceName string `json:"instance_name"`
	NodeName     string `json:"node_name"`
	FromVersion  string `json:"from_version"`
	Status       string `json:"status"`
	ErrorCode    string `json:"error_code"`
	ErrorMessage string `json:"error_message"`
}

type upgradeEvent struct {
	JobID      string `json:"job_id"`
	InstanceID string `json:"instance_id"`
	Status     string `json:"status"`
}

func (m *Module) publish(e upgradeEvent) {
	if m.Bus != nil {
		m.Bus.Publish(events.UpgradeChanged, e.JobID, e)
	}
}

func (m *Module) submit(ctx context.Context, req upgradeRequest) (upgradeJob, error) {
	if !validVersion(req.Version) || len(req.InstanceIDs) < 1 || len(req.InstanceIDs) > 100 {
		return upgradeJob{}, apierr.BadRequest("必须提供合法版本和 1 至 100 个实例")
	}
	seen := map[string]bool{}
	for _, iid := range req.InstanceIDs {
		if iid == "" || len(iid) > 128 || seen[iid] {
			return upgradeJob{}, apierr.BadRequest("实例 ID 不能为空、超长或重复")
		}
		seen[iid] = true
	}
	if m.Upgrades == nil || m.Gateway == nil {
		return upgradeJob{}, apierr.NotImplemented("release.upgrade_dispatch")
	}
	job := upgradeJob{ID: id.New("upg"), TargetVersion: req.Version, Status: "pending", CreatedAt: time.Now().UTC().Truncate(time.Millisecond), Items: []upgradeItem{}}
	now := store.Millis(job.CreatedAt)
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		var pre bool
		err := tx.QueryRowContext(ctx, `SELECT prerelease FROM frp_releases WHERE version=?`, req.Version).Scan(&pre)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && support(req.Version, pre) == "blocked") {
			return apierr.Conflict("version_unavailable", "此 frp 版本不可安装")
		}
		if err != nil {
			return err
		}
		if support(req.Version, pre) == "untested" && !req.AllowUntested {
			return apierr.Conflict("untested_version", "切换至未测试的版本前必须明确确认")
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO upgrade_jobs(id,target_version,status,created_at) VALUES(?,?,'pending',?)`, job.ID, req.Version, now); err != nil {
			return err
		}
		for _, iid := range req.InstanceIDs {
			item := upgradeItem{InstanceID: iid, Status: "pending"}
			var nid, os, arch string
			var deleting sql.NullInt64
			err := tx.QueryRowContext(ctx, `SELECT i.node_id,i.name,i.actual_version,i.deleting_at,n.name,n.os,n.arch FROM instances i JOIN nodes n ON n.id=i.node_id WHERE i.id=?`, iid).
				Scan(&nid, &item.InstanceName, &item.FromVersion, &deleting, &item.NodeName, &os, &arch)
			if errors.Is(err, sql.ErrNoRows) {
				return apierr.NotFound("实例")
			}
			if err != nil {
				return err
			}
			if deleting.Valid {
				return apierr.Conflict("instance_deleting", "正在移除的实例不能切换版本")
			}
			if !m.Gateway.Online(nid) {
				return apierr.Conflict("node_offline", "不能选择离线节点的实例")
			}
			var active bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM upgrade_job_items WHERE instance_id=? AND status IN `+activeItem+`)`, iid).Scan(&active); err != nil {
				return err
			}
			if active {
				return apierr.Conflict("upgrade_in_progress", "实例正在切换版本")
			}
			if _, err := findAsset(ctx, tx, req.Version, os, arch); err != nil {
				if apierr.From(err).Code != "asset_unavailable" {
					return err
				}
				// 文件仅对本实例不可用，不应挡住同批的其他设备。
				item.Status, item.ErrorCode, item.ErrorMessage = "failed", "asset_unavailable", "找不到此版本和平台可安装的官方文件及校验值"
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO upgrade_job_items(job_id,instance_id,from_version,status,error_code,error_message,updated_at) VALUES(?,?,?,?,?,?,?)`,
				job.ID, iid, item.FromVersion, item.Status, item.ErrorCode, item.ErrorMessage, now); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO upgrade_item_runs(job_id,instance_id,node_id,instance_name,node_name,from_version,status,error_code,error_message,updated_at)
				VALUES(?,?,?,?,?,?,?,?,?,?)`, job.ID, iid, nid, item.InstanceName, item.NodeName, item.FromVersion, item.Status, item.ErrorCode, item.ErrorMessage, now); err != nil {
				return err
			}
		}
		if err := updateJob(ctx, tx, job.ID, now); err != nil {
			return err
		}
		if m.Audit != nil {
			if err := m.Audit.Record(ctx, tx, auth.AuditEntry{Actor: "admin", Action: "upgrade.create", TargetType: "upgrade", TargetID: job.ID,
				Detail: map[string]any{"version": req.Version, "instance_count": len(req.InstanceIDs), "allow_untested": req.AllowUntested}}); err != nil {
				return err
			}
		}
		job, err = readJob(ctx, tx, job.ID)
		return err
	})
	if err != nil {
		return upgradeJob{}, err
	}
	for _, item := range job.Items {
		if item.Status == "failed" {
			m.publish(upgradeEvent{job.ID, item.InstanceID, "failed"})
		}
	}
	m.signal()
	return job, nil
}

func readJob(ctx context.Context, q store.Querier, jobID string) (upgradeJob, error) {
	var job upgradeJob
	rows, err := q.QueryContext(ctx, `SELECT j.id,j.target_version,j.status,j.created_at,j.finished_at,
		u.instance_id,COALESCE(u.instance_name,''),COALESCE(u.node_name,''),COALESCE(u.from_version,''),
		COALESCE(u.status,''),COALESCE(u.error_code,''),COALESCE(u.error_message,'')
		FROM upgrade_jobs j LEFT JOIN upgrade_item_runs u ON u.job_id=j.id
		WHERE j.id=? ORDER BY u.instance_id`, jobID)
	if err != nil {
		return job, err
	}
	defer rows.Close()
	job.Items = []upgradeItem{}
	for rows.Next() {
		var item upgradeItem
		var iid sql.NullString
		var created int64
		var finished sql.NullInt64
		if err := rows.Scan(&job.ID, &job.TargetVersion, &job.Status, &created, &finished,
			&iid, &item.InstanceName, &item.NodeName, &item.FromVersion, &item.Status, &item.ErrorCode, &item.ErrorMessage); err != nil {
			return job, err
		}
		job.CreatedAt, job.FinishedAt = store.FromMillis(created), nullableTime(finished)
		if iid.Valid {
			item.InstanceID = iid.String
			job.Items = append(job.Items, item)
		}
	}
	if err := rows.Err(); err != nil {
		return job, err
	}
	if job.ID == "" {
		return job, apierr.NotFound("版本切换任务")
	}
	return job, nil
}

func (m *Module) createUpgrade(w http.ResponseWriter, r *http.Request) error {
	var req upgradeRequest
	if err := httpapi.ReadJSON(r, &req); err != nil {
		return err
	}
	job, err := m.submit(r.Context(), req)
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusAccepted, job)
}

func (m *Module) getUpgrade(w http.ResponseWriter, r *http.Request) error {
	job, err := readJob(r.Context(), m.DB, r.PathValue("id"))
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, job)
}

func (m *Module) listUpgrades(w http.ResponseWriter, r *http.Request) error {
	page, err := httpapi.ParsePage(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	out := httpapi.Page[upgradeJob]{Page: page.Page, PageSize: page.Size, Items: []upgradeJob{}}
	if err := m.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM upgrade_jobs`).Scan(&out.Total); err != nil {
		return err
	}
	ids, err := m.DB.QueryContext(ctx, `SELECT id FROM upgrade_jobs ORDER BY created_at DESC,id DESC LIMIT ? OFFSET ?`, page.Size, page.Offset())
	if err != nil {
		return err
	}
	var jobIDs []string
	for ids.Next() {
		var jid string
		if err := ids.Scan(&jid); err != nil {
			ids.Close()
			return err
		}
		jobIDs = append(jobIDs, jid)
	}
	ids.Close()
	if err := ids.Err(); err != nil {
		return err
	}
	for _, jid := range jobIDs {
		job, err := readJob(ctx, m.DB, jid)
		if err != nil {
			return err
		}
		out.Items = append(out.Items, job)
	}
	return httpapi.WriteJSON(w, http.StatusOK, out)
}

// updateJob 与子项写入处在同一事务；仅成功的子项计为成功，回退不算成功。
func updateJob(ctx context.Context, tx *sql.Tx, jobID string, now int64) error {
	_, err := tx.ExecContext(ctx, `WITH totals AS (
		SELECT COUNT(*) AS n,COUNT(*) FILTER(WHERE status='succeeded') AS ok,
		       COUNT(*) FILTER(WHERE status IN `+activeItem+`) AS active,
		       COUNT(*) FILTER(WHERE status<>'pending') AS started,MAX(updated_at) AS latest
		FROM upgrade_item_runs WHERE job_id=?
	)
	UPDATE upgrade_jobs SET status=(SELECT CASE
		WHEN active>0 THEN CASE WHEN started=0 AND upgrade_jobs.status='pending' THEN 'pending' ELSE 'running' END
		WHEN n=0 OR ok=0 THEN 'failed' WHEN ok=n THEN 'succeeded' ELSE 'partial' END FROM totals),
		finished_at=(SELECT CASE WHEN active=0 THEN COALESCE(latest,?) ELSE NULL END FROM totals) WHERE id=? AND finished_at IS NULL`, jobID, now, jobID)
	return err
}

type workKey struct{ job, instance string }

func (m *Module) advance(ctx context.Context) error {
	rows, err := m.DB.QueryContext(ctx, `SELECT u.job_id,u.instance_id FROM upgrade_item_runs u
		JOIN upgrade_jobs j ON j.id=u.job_id LEFT JOIN node_commands c ON c.id=u.command_id
		WHERE u.status IN `+activeItem+` AND (u.command_id IS NULL OR c.status IN ('succeeded','failed','expired') OR c.id IS NULL)
		ORDER BY j.created_at,j.id,u.instance_id`)
	if err != nil {
		return err
	}
	var work []workKey
	for rows.Next() {
		var k workKey
		if err := rows.Scan(&k.job, &k.instance); err != nil {
			rows.Close()
			return err
		}
		work = append(work, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var workErr error
	for _, k := range work {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := m.advanceItem(ctx, k); err != nil {
			workErr = errors.Join(workErr, err)
		}
	}
	return workErr
}

func (m *Module) advanceItem(ctx context.Context, k workKey) error {
	var changed string
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		var target, stage, nid string
		var cmd, cmdStatus, cmdCode, existingInstance sql.NullString
		var finished, deleting sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT j.target_version,u.status,u.node_id,i.id,i.deleting_at,u.command_id,c.status,c.error_code,c.finished_at
			FROM upgrade_item_runs u JOIN upgrade_jobs j ON j.id=u.job_id LEFT JOIN instances i ON i.id=u.instance_id
			LEFT JOIN node_commands c ON c.id=u.command_id AND c.node_id=u.node_id AND c.type=?
			WHERE u.job_id=? AND u.instance_id=?`, protocol.TypeInstanceUpgrade, k.job, k.instance).
			Scan(&target, &stage, &nid, &existingInstance, &deleting, &cmd, &cmdStatus, &cmdCode, &finished)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && stageRank[stage] == 0) {
			return nil
		}
		if err != nil {
			return err
		}
		now := store.Millis(time.Now())
		if cmd.Valid {
			var status, code, msg string
			switch cmdStatus.String {
			case "pending", "sent":
				return nil
			case "succeeded":
				status = "succeeded"
			case "failed", "expired":
				status, code, msg = commandFailure(cmdStatus.String, cmdCode.String)
			default:
				status, code, msg = "failed", "command_unavailable", "找不到原切换命令，无法确认执行结果"
			}
			if finished.Valid {
				now = finished.Int64
			}
			changed = status
			return setItem(ctx, tx, k, status, code, msg, now)
		}
		if !existingInstance.Valid {
			changed = "failed"
			return setItem(ctx, tx, k, changed, "instance_removed", "实例已移除，无法切换版本", now)
		}
		if deleting.Valid {
			changed = "failed"
			return setItem(ctx, tx, k, changed, "instance_deleting", "实例正在移除，无法切换版本", now)
		}
		if m.Upgrades == nil {
			return nil
		} // 不把尚未安装实际分发器误报为 agent 失败
		// 单节点上的实例逐个切换；另一节点不等待本节点命令的结果。
		var nodeBusy bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM upgrade_item_runs
			WHERE node_id=? AND open_command_id IS NOT NULL AND status IN `+activeItem+`)`, nid).Scan(&nodeBusy); err != nil {
			return err
		}
		if nodeBusy {
			return nil
		}
		// 非法实例或不可用目标只失败当前项；任何半成品命令/修订先回滚。
		if _, err := tx.ExecContext(ctx, "SAVEPOINT upgrade_enqueue"); err != nil {
			return err
		}
		commandID, err := m.Upgrades.Upgrade(ctx, tx, k.job, k.instance, target)
		if err != nil {
			e := apierr.From(err)
			if e.Status >= 500 {
				return err
			}
			if _, err := tx.ExecContext(ctx, "ROLLBACK TO upgrade_enqueue"); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "RELEASE upgrade_enqueue"); err != nil {
				return err
			}
			changed, stage = "failed", e.Code
			if !safeErrorCode.MatchString(stage) {
				stage = "upgrade_enqueue_failed"
			}
			return setItem(ctx, tx, k, changed, stage, "无法登记此实例的版本切换命令", now)
		}
		if _, err := tx.ExecContext(ctx, "RELEASE upgrade_enqueue"); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM node_commands WHERE id=? AND node_id=? AND type=?)`, commandID, nid, protocol.TypeInstanceUpgrade).Scan(&exists); err != nil {
			return err
		}
		if !exists || commandID == "" {
			return errors.New("upgrade enqueuer did not return a durable command ID")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE upgrade_item_runs SET command_id=?,open_command_id=? WHERE job_id=? AND instance_id=?`, commandID, commandID, k.job, k.instance); err != nil {
			return err
		}
		// 未收到 agent 进度前，子项仍为 pending；任务已经登记在节点命令队列中。
		_, err = tx.ExecContext(ctx, `UPDATE upgrade_jobs SET status='running' WHERE id=? AND status='pending'`, k.job)
		return err
	})
	if err == nil && changed != "" {
		m.publish(upgradeEvent{k.job, k.instance, changed})
	}
	return err
}

func setItem(ctx context.Context, tx *sql.Tx, k workKey, status, code, msg string, now int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE upgrade_item_runs SET status=?,error_code=?,error_message=?,updated_at=?,
		open_command_id=CASE WHEN ? THEN NULL ELSE open_command_id END WHERE job_id=? AND instance_id=?`, status, code, msg, now, stageRank[status] == 0, k.job, k.instance); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE upgrade_job_items SET status=?,error_code=?,error_message=?,updated_at=? WHERE job_id=? AND instance_id=?`, status, code, msg, now, k.job, k.instance); err != nil {
		return err
	}
	return updateJob(ctx, tx, k.job, now)
}

func commandFailure(status, code string) (string, string, string) {
	switch {
	case status == "expired" || code == string(protocol.ErrExpired):
		return "failed", "expired", "切换命令已过期且没有收到结果，无法确认是否执行"
	case code == string(protocol.ErrRolledBack):
		return "rolled_back", code, "切换失败，已恢复旧版本与配置"
	case code == string(protocol.ErrRollbackFailed):
		return "failed", code, "切换和恢复均失败，需要人工检查"
	case code == string(protocol.ErrChecksumMismatch):
		return "failed", code, "下载文件的校验值不匹配，未切换版本"
	default:
		if !safeErrorCode.MatchString(code) {
			code = "upgrade_failed"
		}
		return "failed", code, "版本切换失败"
	}
}

func (m *Module) onProgress(ctx context.Context, nid string, msg protocol.Envelope) error {
	var progress protocol.Progress
	if msg.ReplyTo == "" || json.Unmarshal(msg.Payload, &progress) != nil || stageRank[progress.Stage] <= stageRank["pending"] {
		return nil
	}
	var k workKey
	var updated bool
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		var stage string
		err := tx.QueryRowContext(ctx, `SELECT u.job_id,u.instance_id,u.status FROM upgrade_item_runs u
			JOIN node_commands c ON c.id=u.open_command_id
			WHERE u.command_id=? AND c.node_id=? AND c.type=? AND c.status IN ('pending','sent')`, msg.ReplyTo, nid, protocol.TypeInstanceUpgrade).
			Scan(&k.job, &k.instance, &stage)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && (stageRank[stage] == 0 || stageRank[progress.Stage] <= stageRank[stage])) {
			return nil
		}
		if err != nil {
			return err
		}
		updated = true
		return setItem(ctx, tx, k, progress.Stage, "", "", store.Millis(time.Now()))
	})
	if err == nil && updated {
		m.publish(upgradeEvent{k.job, k.instance, progress.Stage})
	}
	return err
}

// UpgradeOutcome 是供告警对账读取的已结束任务状态，不包含节点返回的消息。
type UpgradeOutcome struct {
	ID     string
	Status string // succeeded、failed 或 rolled_back；部分成功也视为 failed
}

func (m *Module) UpgradeOutcomes(ctx context.Context) ([]UpgradeOutcome, error) {
	rows, err := m.DB.QueryContext(ctx, `SELECT j.id, CASE
		WHEN j.status='succeeded' THEN 'succeeded'
		WHEN j.status='failed' AND EXISTS(SELECT 1 FROM upgrade_item_runs u WHERE u.job_id=j.id AND u.status='rolled_back')
		AND NOT EXISTS(SELECT 1 FROM upgrade_item_runs u WHERE u.job_id=j.id AND u.status<>'rolled_back') THEN 'rolled_back'
		ELSE 'failed' END FROM upgrade_jobs j WHERE j.finished_at IS NOT NULL ORDER BY j.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UpgradeOutcome{}
	for rows.Next() {
		var item UpgradeOutcome
		if err := rows.Scan(&item.ID, &item.Status); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
