package release

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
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

const (
	// CapUpgrade 的协议值由 O2 声明；合并后可直接使用 protocol.CapUpgrade。
	upgradeCapability = "upgrade"
	commandTTL        = time.Hour
	queueTTL          = time.Hour // 每个子项从提交到登记命令的总期限。
	offlineGrace      = 10 * time.Minute
	dependencyGrace   = 10 * time.Minute
	upgradeHistory    = 90 * 24 * time.Hour
)

func canUpgrade(ctx context.Context, q store.Querier, nid string) (string, string, bool, error) {
	var os, arch, raw string
	if err := q.QueryRowContext(ctx, `SELECT os,arch,capabilities FROM nodes WHERE id=?`, nid).Scan(&os, &arch, &raw); err != nil {
		return "", "", false, err
	}
	var caps []string
	if err := json.Unmarshal([]byte(raw), &caps); err != nil {
		return os, arch, false, nil
	}
	return os, arch, slices.Contains(caps, upgradeCapability), nil
}

func (m *Module) submit(ctx context.Context, req upgradeRequest) (upgradeJob, error) {
	var fields []apierr.FieldError
	if !validVersion(req.Version) {
		fields = append(fields, apierr.FieldError{Field: "version", Code: "invalid", Message: "必须提供合法版本"})
	}
	badIDs := len(req.InstanceIDs) < 1 || len(req.InstanceIDs) > 100
	seen := map[string]bool{}
	for _, iid := range req.InstanceIDs {
		if iid == "" || len(iid) > 128 || seen[iid] {
			badIDs = true
			break
		}
		seen[iid] = true
	}
	if badIDs {
		fields = append(fields, apierr.FieldError{Field: "instance_ids", Code: "invalid", Message: "必须提供 1 至 100 个非空且不重复的实例 ID"})
	}
	if len(fields) > 0 {
		return upgradeJob{}, apierr.Validation(fields...)
	}
	if m.Upgrades == nil || m.Gateway == nil {
		return upgradeJob{}, apierr.NotImplemented("release.upgrade_dispatch")
	}
	if err := m.Upgrades.CheckUpgrade(ctx); err != nil {
		return upgradeJob{}, err
	}
	job := upgradeJob{ID: id.New("upg"), TargetVersion: req.Version, Status: "pending", CreatedAt: m.now().UTC().Truncate(time.Millisecond), Items: []upgradeItem{}}
	now := store.Millis(job.CreatedAt)
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		policy, issue, err := catalogPolicy(ctx, tx, req.Version)
		if err != nil {
			return err
		}
		if issue == "checksum_changed" {
			return apierr.Conflict("release_checksum_changed", "此版本的官方校验值发生变化，已禁止安装")
		}
		if policy == "blocked" {
			return apierr.Conflict("version_unavailable", "此 frp 版本不可安装")
		}
		if policy == "untested" && !req.AllowUntested {
			return apierr.Conflict("untested_version", "切换至未测试的版本前必须明确确认")
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO upgrade_jobs(id,target_version,status,created_at) VALUES(?,?,'pending',?)`, job.ID, req.Version, now); err != nil {
			return err
		}
		for _, iid := range req.InstanceIDs {
			item := upgradeItem{InstanceID: iid, Status: "pending"}
			var nid, desired, sum string
			var deleting sql.NullInt64
			err := tx.QueryRowContext(ctx, `SELECT i.node_id,i.name,i.actual_version,i.desired_version,i.deleting_at,n.name FROM instances i JOIN nodes n ON n.id=i.node_id WHERE i.id=?`, iid).
				Scan(&nid, &item.InstanceName, &item.FromVersion, &desired, &deleting, &item.NodeName)
			if errors.Is(err, sql.ErrNoRows) {
				return apierr.NotFound("实例")
			}
			if err != nil {
				return err
			}
			if deleting.Valid {
				return apierr.Conflict("instance_deleting", "正在移除的实例不能切换版本")
			}
			var active bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM upgrade_item_runs WHERE instance_id=? AND status IN `+activeItem+`)`, iid).Scan(&active); err != nil {
				return err
			}
			if active {
				return apierr.Conflict("upgrade_in_progress", "实例正在切换版本")
			}
			if !m.Gateway.Online(nid) {
				return apierr.Conflict("node_offline", "不能选择离线节点的实例")
			}
			os, arch, capable, err := canUpgrade(ctx, tx, nid)
			if err != nil {
				return err
			}
			switch {
			case item.FromVersion == req.Version && desired == req.Version:
				item.Status = "succeeded" // 已是目标，不再入队。
			case !capable:
				item.Status, item.ErrorCode, item.ErrorMessage = "failed", "upgrade_unsupported", "节点不支持版本切换"
			default:
				a, err := m.ResolveAsset(ctx, tx, req.Version, os, arch)
				if err != nil {
					if apierr.From(err).Code != "asset_unavailable" {
						return err
					}
					item.Status, item.ErrorCode, item.ErrorMessage = "failed", "asset_unavailable", "找不到此版本和平台可安装的官方文件及校验值"
				} else {
					sum = a.SHA256
				}
			}
			at := now
			if stageRank[item.Status] == 0 {
				at, err = terminalTime(ctx, tx, iid, now)
				if err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO upgrade_job_items(job_id,instance_id,from_version,status,error_code,error_message,updated_at) VALUES(?,?,?,?,?,?,?)`,
				job.ID, iid, item.FromVersion, item.Status, item.ErrorCode, item.ErrorMessage, at); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO upgrade_item_runs(job_id,instance_id,node_id,instance_name,node_name,from_version,status,error_code,error_message,updated_at,sha256)
				VALUES(?,?,?,?,?,?,?,?,?,?,?)`, job.ID, iid, nid, item.InstanceName, item.NodeName, item.FromVersion, item.Status, item.ErrorCode, item.ErrorMessage, at, sum); err != nil {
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
		if stageRank[item.Status] == 0 {
			m.publish(upgradeEvent{job.ID, item.InstanceID, item.Status})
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
	return summarizeJob(ctx, tx, jobID, now, false)
}

func summarizeJob(ctx context.Context, q store.Querier, jobID string, now int64, restored bool) error {
	_, err := q.ExecContext(ctx, `WITH totals AS (
		SELECT COUNT(*) AS n,COUNT(*) FILTER(WHERE status='succeeded') AS ok,
		       COUNT(*) FILTER(WHERE status IN `+activeItem+`) AS active,
		       COUNT(*) FILTER(WHERE status<>'pending') AS started,MAX(updated_at) AS latest
		FROM upgrade_item_runs WHERE job_id=?
	)
	UPDATE upgrade_jobs SET status=(SELECT CASE
		WHEN active>0 THEN CASE WHEN started=0 AND upgrade_jobs.status='pending' THEN 'pending' ELSE 'running' END
		WHEN n=0 OR ok=0 THEN 'failed' WHEN ok=n THEN 'succeeded' ELSE 'partial' END FROM totals),
		finished_at=(SELECT CASE WHEN active=0 THEN COALESCE(latest,?) ELSE NULL END FROM totals) WHERE id=? AND (finished_at IS NULL OR ?)`, jobID, now, jobID, restored)
	return err
}

type workKey struct{ job, instance string }

// ResetAfterRestore 由备份模块在恢复事务中调用。它应先标记未结束的节点命令为 expired，
// 再调用本函数。清除保留引用、关闭升级任务；重复调用不改已结束记录。
func ResetAfterRestore(ctx context.Context, q store.Querier) error {
	return closeRestoredRuns(ctx, q, store.Millis(time.Now()), false)
}

func closeRestoredRuns(ctx context.Context, q store.Querier, now int64, closedOnly bool) error {
	statusFilter := `j.finished_at IS NULL OR u.instance_id IS NOT NULL`
	if closedOnly {
		statusFilter = `j.finished_at IS NOT NULL AND u.instance_id IS NOT NULL`
	}
	rows, err := q.QueryContext(ctx, `SELECT j.id,u.instance_id FROM upgrade_jobs j LEFT JOIN upgrade_item_runs u
		ON u.job_id=j.id AND u.status IN `+activeItem+` WHERE `+statusFilter)
	if err != nil {
		return err
	}
	jobs := map[string]bool{}
	var work []workKey
	for rows.Next() {
		var job string
		var instance sql.NullString
		if err := rows.Scan(&job, &instance); err != nil {
			rows.Close()
			return err
		}
		jobs[job] = true
		if instance.Valid {
			work = append(work, workKey{job, instance.String})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, k := range work {
		if err := writeItem(ctx, q, k, "failed", "restored", "恢复备份后不再执行旧升级", now); err != nil {
			return err
		}
	}
	for job := range jobs {
		if err := summarizeJob(ctx, q, job, now, true); err != nil {
			return err
		}
	}
	return nil
}

// onUpgradeConnect 确认跨过了一次重连，之前的离线时间不计入下一次离线。
func (m *Module) onUpgradeConnect(ctx context.Context, nid string, _ protocol.Hello) error {
	_, err := m.DB.ExecContext(ctx, `UPDATE upgrade_item_runs SET offline_since=NULL,next_attempt_at=0
  WHERE node_id=? AND command_id IS NULL AND offline_since IS NOT NULL AND status IN `+activeItem, nid)
	if err == nil {
		m.signal()
	}
	return err
}

func clearOfflineWait(ctx context.Context, q store.Querier, nid string) error {
	_, err := q.ExecContext(ctx, `UPDATE upgrade_item_runs SET offline_since=NULL, next_attempt_at=0
   WHERE node_id=? AND command_id IS NULL AND offline_since IS NOT NULL AND status IN `+activeItem, nid)
	return err
}

func (m *Module) advance(ctx context.Context) error {
	now := store.Millis(m.now())
	// 兼容旧版恢复逻辑：把已关闭父任务里遗留的活动子项先收尾，不可再次发包。
	var stale bool
	if err := m.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM upgrade_item_runs u JOIN upgrade_jobs j ON j.id=u.job_id
		WHERE j.finished_at IS NOT NULL AND u.status IN `+activeItem+`)`).Scan(&stale); err != nil {
		return err
	}
	if stale {
		if err := m.DB.Tx(ctx, func(tx *sql.Tx) error { return closeRestoredRuns(ctx, tx, now, true) }); err != nil {
			return err
		}
	}
	// 先处理已落库的结果，再考虑每节点最早的一个未入队子项。
	rows, err := m.DB.QueryContext(ctx, `WITH ready AS (
		SELECT u.job_id,u.instance_id,
			ROW_NUMBER() OVER (PARTITION BY u.node_id ORDER BY j.created_at,j.id,u.instance_id) AS pos
		FROM upgrade_item_runs u JOIN upgrade_jobs j ON j.id=u.job_id
		WHERE j.finished_at IS NULL AND u.command_id IS NULL AND u.status IN `+activeItem+`
			AND (u.next_attempt_at<=? OR j.created_at<=? OR NOT EXISTS(SELECT 1 FROM node_credentials nc WHERE nc.node_id=u.node_id AND nc.status='active'))
	), work AS (
		SELECT u.job_id,u.instance_id,0 AS priority FROM upgrade_item_runs u JOIN upgrade_jobs j ON j.id=u.job_id
		LEFT JOIN node_commands c ON c.id=u.open_command_id
		WHERE j.finished_at IS NULL AND u.status IN `+activeItem+` AND u.command_id IS NOT NULL
			AND (c.status IN ('succeeded','failed','expired') OR c.id IS NULL)
		UNION ALL SELECT job_id,instance_id,1 FROM ready WHERE pos=1
	) SELECT job_id,instance_id FROM work ORDER BY priority,job_id,instance_id`, now, now-queueTTL.Milliseconds())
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
	var failed bool
	for _, k := range work {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := m.advanceItem(ctx, k); err != nil && ctx.Err() == nil {
			m.Log.Warn("升级子项暂未完成对账", "job_id", k.job, "instance_id", k.instance, "error_type", fmt.Sprintf("%T", err), "code", apierr.From(err).Code)
			failed = true
		}
	}
	if failed {
		return errors.New("some upgrade work could not be reconciled")
	}
	return nil
}

func (m *Module) advanceItem(ctx context.Context, k workKey) error {
	var changed []upgradeEvent
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		var target, stage, nid, pinnedSum string
		var cmd, cmdStatus, cmdCode, existingInstance sql.NullString
		var finished, deleting, offlineSince, retryStarted, dependencySince sql.NullInt64
		var retryCount int
		var nextAttempt, created int64
		err := tx.QueryRowContext(ctx, `SELECT j.target_version,u.status,u.node_id,i.id,i.deleting_at,u.command_id,c.status,c.error_code,c.finished_at,
			u.sha256,u.offline_since,u.next_attempt_at,u.retry_started_at,u.dependency_since,u.retry_count,j.created_at
			FROM upgrade_item_runs u JOIN upgrade_jobs j ON j.id=u.job_id LEFT JOIN instances i ON i.id=u.instance_id
			LEFT JOIN node_commands c ON c.id=u.open_command_id AND c.node_id=u.node_id AND c.type=?
			WHERE u.job_id=? AND u.instance_id=? AND j.finished_at IS NULL`, protocol.TypeInstanceUpgrade, k.job, k.instance).
			Scan(&target, &stage, &nid, &existingInstance, &deleting, &cmd, &cmdStatus, &cmdCode, &finished, &pinnedSum, &offlineSince, &nextAttempt, &retryStarted, &dependencySince, &retryCount, &created)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && stageRank[stage] == 0) {
			return nil
		}
		if err != nil {
			return err
		}
		now := store.Millis(m.now())
		finish := func(status, code, msg string, at int64) error {
			changed = append(changed, upgradeEvent{k.job, k.instance, status})
			return setItem(ctx, tx, k, status, code, msg, at)
		}
		failNode := func(code, msg string) error {
			events, err := failUnqueued(ctx, tx, nid, code, msg, now)
			changed = append(changed, events...)
			return err
		}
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
			at := now
			if finished.Valid {
				at = finished.Int64
			}
			if err := finish(status, code, msg, at); err != nil {
				return err
			}
			if code == "expired" {
				return failNode("expired", "同一节点的前序切换命令已过期，未登记此切换")
			}
			return nil
		}
		if !existingInstance.Valid {
			return finish("failed", "instance_removed", "实例已移除，无法切换版本", now)
		}
		if deleting.Valid {
			return finish("failed", "instance_deleting", "实例正在移除，无法切换版本", now)
		}
		var credential, open bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM node_credentials WHERE node_id=? AND status='active'),
			EXISTS(SELECT 1 FROM upgrade_item_runs WHERE node_id=? AND open_command_id IS NOT NULL AND status IN `+activeItem+`)`, nid, nid).
			Scan(&credential, &open); err != nil {
			return err
		}
		if !credential {
			return failNode("node_credential_unavailable", "节点没有有效凭证，未登记切换命令")
		}
		if now-created >= queueTTL.Milliseconds() {
			return finish("failed", "expired", "超过登记切换命令的总期限", now)
		}
		if now < nextAttempt {
			return nil
		}
		waitOffline := func() error {
			since := now
			if offlineSince.Valid {
				since = offlineSince.Int64
			}
			deadline := since + offlineGrace.Milliseconds()
			if now >= deadline {
				return failNode("node_offline", "节点离线超过等待期限，未登记切换命令")
			}
			_, err := tx.ExecContext(ctx, `UPDATE upgrade_item_runs SET offline_since=COALESCE(offline_since,?),next_attempt_at=?
				WHERE node_id=? AND command_id IS NULL AND status IN `+activeItem,
				since, min(deadline, now+time.Minute.Milliseconds()), nid)
			return err
		}
		if m.Gateway == nil || !m.Gateway.Online(nid) {
			return waitOffline()
		}
		if open {
			return clearOfflineWait(ctx, tx, nid)
		}
		if m.Upgrades == nil {
			return finish("failed", "not_implemented", "版本切换下发尚未接入", now)
		}
		os, arch, capable, err := canUpgrade(ctx, tx, nid)
		if err != nil {
			return err
		}
		if !capable {
			return finish("failed", "upgrade_unsupported", "节点不再支持版本切换", now)
		}
		a, err := m.ResolveAsset(ctx, tx, target, os, arch)
		if err != nil {
			e := apierr.From(err)
			if e.Status >= 500 && e.Status != http.StatusNotImplemented {
				return err
			}
			return finish("failed", e.Code, "确认时的官方文件目前不可安装", now)
		}
		if !validSum(pinnedSum) || a.SHA256 != pinnedSum {
			return finish("failed", "upgrade_asset_changed", "文件校验值与任务创建时不一致，未登记切换命令", now)
		}
		if _, err := tx.ExecContext(ctx, "SAVEPOINT upgrade_enqueue"); err != nil {
			return err
		}
		commandID, sendErr := m.Upgrades.Upgrade(ctx, tx, k.job, k.instance, target)
		if sendErr == nil {
			var valid bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM node_commands WHERE id=? AND node_id=? AND type=? AND status='pending'
				AND expires_at>created_at AND expires_at-created_at<=? AND expires_at>?)`, commandID, nid, protocol.TypeInstanceUpgrade, commandTTL.Milliseconds(), now).
				Scan(&valid); err != nil {
				return err
			}
			if commandID == "" || !valid {
				sendErr = errors.New("invalid upgrade command reference or expiration")
			}
		}
		if sendErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if _, err := tx.ExecContext(ctx, "ROLLBACK TO upgrade_enqueue"); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "RELEASE upgrade_enqueue"); err != nil {
				return err
			}
			e := apierr.From(sendErr)
			if e.Status == http.StatusNotImplemented {
				return finish("failed", "not_implemented", "版本切换下发尚未接入", now)
			}
			if e.Code == "node_offline" {
				return waitOffline()
			}
			if err := clearOfflineWait(ctx, tx, nid); err != nil {
				return err
			}
			if e.Code == "node_credential_unavailable" {
				return failNode(e.Code, "节点没有有效凭证，未登记切换命令")
			}
			waitDependency := e.Code == "waiting_dependency" || e.Code == "port_occupied"
			if waitDependency {
				first := now
				if dependencySince.Valid {
					first = dependencySince.Int64
				}
				deadline := first + dependencyGrace.Milliseconds()
				if now >= deadline {
					return finish("failed", e.Code, "等待部署条件超过期限，未登记切换命令", now)
				}
				_, err := tx.ExecContext(ctx, `UPDATE upgrade_item_runs SET dependency_since=?,next_attempt_at=? WHERE job_id=? AND instance_id=?`, first, min(deadline, now+(30*time.Second).Milliseconds()), k.job, k.instance)
				return err
			}
			if e.Status >= 500 {
				first := now
				if retryStarted.Valid {
					first = retryStarted.Int64
				}
				count := retryCount + 1
				if count >= 5 || now-first >= dependencyGrace.Milliseconds() {
					m.Log.Warn("升级命令登记超过重试上限", "job_id", k.job, "instance_id", k.instance, "code", e.Code, "error_type", fmt.Sprintf("%T", sendErr))
					return finish("failed", "upgrade_enqueue_failed", "登记切换命令失败，已达到重试上限", now)
				}
				next := now + (5 * time.Second << uint(count-1)).Milliseconds()
				_, err := tx.ExecContext(ctx, `UPDATE upgrade_item_runs SET retry_count=?,retry_started_at=?,next_attempt_at=? WHERE job_id=? AND instance_id=?`, count, first, next, k.job, k.instance)
				return err
			}
			code := e.Code
			if !safeErrorCode.MatchString(code) {
				code = "upgrade_enqueue_failed"
			}
			return finish("failed", code, "无法登记此实例的版本切换命令", now)
		}
		if _, err := tx.ExecContext(ctx, "RELEASE upgrade_enqueue"); err != nil {
			return err
		}
		// 只有成功登记命令，才确认节点已恢复而不是仅有在线信号。
		if err := clearOfflineWait(ctx, tx, nid); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE upgrade_item_runs SET command_id=?,open_command_id=? WHERE job_id=? AND instance_id=?`, commandID, commandID, k.job, k.instance); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE upgrade_jobs SET status='running' WHERE id=? AND status='pending'`, k.job)
		return err
	})
	if err == nil {
		for _, e := range changed {
			m.publish(e)
		}
	}
	return err
}

func failUnqueued(ctx context.Context, tx *sql.Tx, nid, code, msg string, now int64) ([]upgradeEvent, error) {
	rows, err := tx.QueryContext(ctx, `SELECT u.job_id,u.instance_id FROM upgrade_item_runs u JOIN upgrade_jobs j ON j.id=u.job_id
		WHERE u.node_id=? AND u.command_id IS NULL AND j.finished_at IS NULL AND u.status IN `+activeItem, nid)
	if err != nil {
		return nil, err
	}
	var events []upgradeEvent
	for rows.Next() {
		e := upgradeEvent{Status: "failed"}
		if err := rows.Scan(&e.JobID, &e.InstanceID); err != nil {
			rows.Close()
			return nil, err
		}
		events = append(events, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, e := range events {
		if err := setItem(ctx, tx, workKey{e.JobID, e.InstanceID}, e.Status, code, msg, now); err != nil {
			return nil, err
		}
	}
	return events, nil
}

// terminalTime 保证单实例的终态顺序不依赖墙钟或命令完成时间；告警按此去重。
func terminalTime(ctx context.Context, q store.Querier, instance string, at int64) (int64, error) {
	var latest sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT MAX(updated_at) FROM upgrade_item_runs
		WHERE instance_id=? AND status IN ('succeeded','failed','rolled_back')`, instance).Scan(&latest)
	if latest.Valid {
		at = max(at, latest.Int64+1)
	}
	return at, err
}

func setItem(ctx context.Context, tx *sql.Tx, k workKey, status, code, msg string, now int64) error {
	if err := writeItem(ctx, tx, k, status, code, msg, now); err != nil {
		return err
	}
	return updateJob(ctx, tx, k.job, now)
}

func writeItem(ctx context.Context, q store.Querier, k workKey, status, code, msg string, now int64) error {
	terminal := stageRank[status] == 0
	if terminal {
		var err error
		now, err = terminalTime(ctx, q, k.instance, now)
		if err != nil {
			return err
		}
	}
	if _, err := q.ExecContext(ctx, `UPDATE upgrade_item_runs SET status=?,error_code=?,error_message=?,updated_at=?,
		open_command_id=CASE WHEN ? THEN NULL ELSE open_command_id END WHERE job_id=? AND instance_id=?`, status, code, msg, now, terminal, k.job, k.instance); err != nil {
		return err
	}
	_, err := q.ExecContext(ctx, `UPDATE upgrade_job_items SET status=?,error_code=?,error_message=?,updated_at=? WHERE job_id=? AND instance_id=?`, status, code, msg, now, k.job, k.instance)
	return err
}

func commandFailure(status, code string) (string, string, string) {
	switch {
	case status == "expired" || code == string(protocol.ErrExpired):
		return "failed", "expired", "切换命令已过期且没有收到结果，无法确认是否执行"
	case code == string(protocol.ErrRolledBack):
		return "rolled_back", code, "切换失败，已恢复旧版本与配置"
	case code == string(protocol.ErrInterrupted):
		return "rolled_back", code, "切换中断，节点已恢复旧配置"
	case code == string(protocol.ErrConfigInvalid):
		return "failed", code, "新版本未通过配置校验，旧进程不受影响"
	case code == string(protocol.ErrDownloadFailed):
		return "failed", code, "下载失败，旧进程不受影响"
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
	const progressQuery = `SELECT u.job_id,u.instance_id,u.status FROM upgrade_item_runs u
		JOIN upgrade_jobs j ON j.id=u.job_id JOIN node_commands c ON c.id=u.open_command_id
		WHERE u.open_command_id=? AND c.node_id=? AND c.type=? AND c.status IN ('pending','sent') AND j.finished_at IS NULL`
	query := func(q store.Querier) (workKey, bool, error) {
		var k workKey
		var stage string
		err := q.QueryRowContext(ctx, progressQuery, msg.ReplyTo, nid, protocol.TypeInstanceUpgrade).Scan(&k.job, &k.instance, &stage)
		if errors.Is(err, sql.ErrNoRows) {
			return k, false, nil
		}
		return k, stageRank[stage] > 0 && stageRank[progress.Stage] > stageRank[stage], err
	}
	if _, relevant, err := query(m.DB); err != nil || !relevant {
		return err
	}
	var k workKey
	var updated bool
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		var err error
		k, updated, err = query(tx)
		if err != nil || !updated {
			return err
		}
		return setItem(ctx, tx, k, progress.Stage, "", "", store.Millis(m.now()))
	})
	if err == nil && updated {
		m.publish(upgradeEvent{k.job, k.instance, progress.Stage})
	}
	return err
}

// UpgradeOutcome 是单实例的最近终态，供 S4a 以 InstanceID 去重。
type UpgradeOutcome struct {
	ID         string // 升级任务 ID，事件关联用
	InstanceID string
	Name       string
	Status     string // succeeded、failed 或 rolled_back
	FinishedAt time.Time
}

const latestUpgradeRuns = `SELECT job_id,instance_id,instance_name,status,updated_at,
	ROW_NUMBER() OVER (PARTITION BY instance_id ORDER BY updated_at DESC,job_id DESC) AS pos
	FROM upgrade_item_runs WHERE status IN ('succeeded','failed','rolled_back')`

func (m *Module) UpgradeOutcomes(ctx context.Context) ([]UpgradeOutcome, error) {
	rows, err := m.DB.QueryContext(ctx, `WITH latest AS (`+latestUpgradeRuns+`)
		SELECT job_id,instance_id,instance_name,status,updated_at FROM latest WHERE pos=1 ORDER BY instance_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UpgradeOutcome{}
	for rows.Next() {
		var row UpgradeOutcome
		var at int64
		if err := rows.Scan(&row.ID, &row.InstanceID, &row.Name, &row.Status, &at); err != nil {
			return nil, err
		}
		row.FinishedAt = store.FromMillis(at)
		out = append(out, row)
	}
	return out, rows.Err()
}

func (m *Module) pruneUpgrades(ctx context.Context, now time.Time) error {
	// 限量清理；每个存在的实例保留其最近终态，便于告警在重启后恢复。
	_, err := m.DB.ExecContext(ctx, `WITH latest AS (`+latestUpgradeRuns+`),
		keep AS (SELECT l.job_id FROM latest l JOIN instances i ON i.id=l.instance_id WHERE l.pos=1)
		DELETE FROM upgrade_jobs WHERE id IN (SELECT j.id FROM upgrade_jobs j WHERE j.finished_at<?
			AND NOT EXISTS(SELECT 1 FROM keep WHERE job_id=j.id)
			AND NOT EXISTS(SELECT 1 FROM upgrade_item_runs u WHERE u.job_id=j.id AND u.status IN `+activeItem+`)
			ORDER BY j.finished_at LIMIT 200)`, store.Millis(now.Add(-upgradeHistory)))
	return err
}
