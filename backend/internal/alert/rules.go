package alert

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/id"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const (
	nodeOffline      = "node_offline"
	instanceDown     = "instance_down"
	tunnelError      = "tunnel_error"
	deployFailed     = "deploy_failed"
	upgradeFailed    = "upgrade_failed"
	trafficThreshold = "traffic_threshold"
	loginFailed      = "login_failed"
	backupFailed     = "backup_failed"
)

type ruleParams struct {
	TargetIDs     []string `json:"target_ids,omitempty"`
	TrafficBytes  *int64   `json:"traffic_bytes,omitempty"`
	TrafficPeriod string   `json:"traffic_period,omitempty"`
	FailureCount  *int     `json:"failure_count,omitempty"`
}
type rule struct {
	ID               string                `json:"id"`
	Name             string                `json:"name"`
	Type             string                `json:"type"`
	Enabled          bool                  `json:"enabled"`
	ChannelIDs       []string              `json:"channel_ids"`
	Params           ruleParams            `json:"params"`
	ForSeconds       int                   `json:"for_seconds"`
	CooldownSeconds  int                   `json:"cooldown_seconds"`
	NotifyRecovery   bool                  `json:"notify_recovery"`
	CreatedAt        time.Time             `json:"created_at"`
	UpdatedAt        time.Time             `json:"updated_at"`
	OutcomeBaseline  map[string]outcomeKey `json:"-"`
	OutcomeWatermark sql.NullInt64         `json:"-"`
	EnabledAt        time.Time             `json:"-"`
	SourceStatus     string                `json:"source_status"`
	SourceMessage    *string               `json:"source_message"`
}
type rulePatch struct {
	Name            *string     `json:"name"`
	Enabled         *bool       `json:"enabled"`
	ChannelIDs      *[]string   `json:"channel_ids"`
	Params          *ruleParams `json:"params"`
	ForSeconds      *int        `json:"for_seconds"`
	CooldownSeconds *int        `json:"cooldown_seconds"`
	NotifyRecovery  *bool       `json:"notify_recovery"`
}
type ruleCreate struct {
	rulePatch
	Type string `json:"type"`
}

func (r *rule) apply(p rulePatch) error {
	if p.Name != nil {
		r.Name = *p.Name
	}
	if !validName(r.Name) {
		return invalid("name", "名称应为 1 至 64 个字符")
	}
	if p.Enabled != nil {
		r.Enabled = *p.Enabled
	}
	if p.ChannelIDs != nil {
		r.ChannelIDs = *p.ChannelIDs
	}
	if p.Params != nil {
		r.Params = *p.Params
	}
	if p.ForSeconds != nil {
		r.ForSeconds = *p.ForSeconds
	}
	if p.CooldownSeconds != nil {
		r.CooldownSeconds = *p.CooldownSeconds
	}
	if p.NotifyRecovery != nil {
		r.NotifyRecovery = *p.NotifyRecovery
	}
	if r.ForSeconds < 0 || r.ForSeconds > 86400 {
		return invalid("for_seconds", "持续时间须为 0 至 86400 秒")
	}
	if r.CooldownSeconds < 0 || r.CooldownSeconds > 604800 {
		return invalid("cooldown_seconds", "冷却时间须为 0 至 604800 秒")
	}
	switch r.Type {
	case nodeOffline, instanceDown, tunnelError, deployFailed, upgradeFailed, backupFailed:
	case trafficThreshold:
		if r.Params.TrafficBytes == nil || *r.Params.TrafficBytes < 1 {
			return invalid("params.traffic_bytes", "流量阈值必须大于 0")
		}
	case loginFailed:
	default:
		return invalid("type", "未知告警规则类型")
	}
	if n := r.Params.TrafficBytes; n != nil && *n < 1 {
		return invalid("params.traffic_bytes", "流量阈值必须大于 0")
	}
	if s := r.Params.TrafficPeriod; s != "" && s != "day" && s != "month" {
		return invalid("params.traffic_period", "周期必须是 day 或 month")
	}
	if n := r.Params.FailureCount; n != nil && *n < 1 {
		return invalid("params.failure_count", "次数必须大于 0")
	}
	for _, key := range r.Params.TargetIDs {
		allowed := false
		switch r.Type {
		case nodeOffline:
			allowed = hasIDPrefix(key, "nod_")
		case tunnelError:
			allowed = hasIDPrefix(key, "tun_")
		case instanceDown:
			node, instance, composite := strings.Cut(key, "/")
			allowed = (!composite && hasIDPrefix(key, "ins_")) || (composite && hasIDPrefix(node, "nod_") && hasIDPrefix(instance, "ins_"))
		case upgradeFailed, deployFailed:
			allowed = hasIDPrefix(key, "ins_")
		case trafficThreshold:
			allowed = key == "all" || hasIDPrefix(key, "nod_") || hasIDPrefix(key, "tun_") || hasIDPrefix(key, "ins_")
		case loginFailed, backupFailed:
			allowed = key == "panel"
		}
		if !allowed {
			return invalid("params.target_ids", "对象 ID 与告警规则类型不匹配")
		}
	}
	seen := map[string]bool{}
	for _, ch := range r.ChannelIDs {
		if ch == "" || seen[ch] {
			return invalid("channel_ids", "通知渠道不能重复或为空")
		}
		seen[ch] = true
	}
	return nil
}

const ruleCols = `r.id,r.name,r.type,r.enabled,r.params,r.for_seconds,r.cooldown_seconds,r.notify_recovery,r.created_at,r.updated_at,COALESCE(NULLIF(r.enabled_at,0),r.created_at),r.outcome_watermark,r.outcome_baseline,
 (SELECT json_group_array(channel_id ORDER BY channel_id) FROM alert_rule_channels WHERE rule_id=r.id)`

func scanRule(scan func(...any) error) (rule, error) {
	var r rule
	var params, channels string
	var baseline sql.NullString
	var created, updated, enabled int64
	err := scan(&r.ID, &r.Name, &r.Type, &r.Enabled, &params, &r.ForSeconds, &r.CooldownSeconds, &r.NotifyRecovery, &created, &updated, &enabled, &r.OutcomeWatermark, &baseline, &channels)
	if err != nil {
		return r, err
	}
	if json.Unmarshal([]byte(params), &r.Params) != nil || json.Unmarshal([]byte(channels), &r.ChannelIDs) != nil {
		return r, errors.New("无法读取告警规则")
	}
	if baseline.Valid && json.Unmarshal([]byte(baseline.String), &r.OutcomeBaseline) != nil {
		return r, errors.New("无法读取告警规则的初始结果")
	}
	r.CreatedAt, r.UpdatedAt, r.EnabledAt = store.FromMillis(created), store.FromMillis(updated), store.FromMillis(enabled)
	return r, nil
}
func readRules(ctx context.Context, q store.Querier, where string) ([]rule, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+ruleCols+` FROM alert_rules r `+where+` ORDER BY r.created_at,r.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []rule{}
	for rows.Next() {
		r, err := scanRule(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
func getRule(ctx context.Context, q store.Querier, key string) (rule, error) {
	r, err := scanRule(q.QueryRowContext(ctx, `SELECT `+ruleCols+` FROM alert_rules r WHERE r.id=?`, key).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		err = apierr.NotFound("告警规则")
	}
	return r, err
}
func saveRule(ctx context.Context, tx *sql.Tx, r rule, create bool) error {
	raw, _ := json.Marshal(r.Params)
	var baseline any
	if r.OutcomeBaseline != nil {
		data, _ := json.Marshal(r.OutcomeBaseline)
		baseline = string(data)
	}
	var err error
	if create {
		_, err = tx.ExecContext(ctx, `INSERT INTO alert_rules(id,name,type,enabled,params,for_seconds,cooldown_seconds,notify_recovery,created_at,updated_at,enabled_at,outcome_watermark,outcome_baseline) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, r.ID, r.Name, r.Type, r.Enabled, string(raw), r.ForSeconds, r.CooldownSeconds, r.NotifyRecovery, store.Millis(r.CreatedAt), store.Millis(r.UpdatedAt), store.Millis(r.EnabledAt), r.OutcomeWatermark, baseline)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE alert_rules SET name=?,enabled=?,params=?,for_seconds=?,cooldown_seconds=?,notify_recovery=?,updated_at=?,enabled_at=?,outcome_watermark=?,outcome_baseline=? WHERE id=?`, r.Name, r.Enabled, string(raw), r.ForSeconds, r.CooldownSeconds, r.NotifyRecovery, store.Millis(r.UpdatedAt), store.Millis(r.EnabledAt), r.OutcomeWatermark, baseline, r.ID)
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM alert_rule_channels WHERE rule_id=?`, r.ID); err != nil {
		return err
	}
	for _, ch := range r.ChannelIDs {
		result, err := tx.ExecContext(ctx, `INSERT INTO alert_rule_channels(rule_id,channel_id) SELECT ?,id FROM alert_channels WHERE id=?`, r.ID, ch)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return invalid("channel_ids", "通知渠道不存在")
		}
	}
	return nil
}
func (m *Module) listRules(w http.ResponseWriter, req *http.Request) error {
	r, err := readRules(req.Context(), m.DB, "")
	if err != nil {
		return err
	}
	for i := range r {
		m.sourceView(req.Context(), &r[i])
	}
	return httpapi.WriteJSON(w, 200, map[string]any{"items": r})
}
func (m *Module) createRule(w http.ResponseWriter, req *http.Request) error {
	var p ruleCreate
	if err := readBody(req, &p); err != nil {
		return err
	}
	if p.ChannelIDs == nil {
		return invalid("channel_ids", "请提供通知渠道列表")
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	r := rule{ID: id.New(id.Rule), Type: p.Type, Enabled: true, CooldownSeconds: 3600, NotifyRecovery: true, CreatedAt: now, UpdatedAt: now, EnabledAt: now}
	if err := r.apply(p.rulePatch); err != nil {
		return err
	}
	if r.Enabled {
		r.OutcomeWatermark, r.OutcomeBaseline = m.outcomeBaseline(req.Context(), r.Type)
	}
	if err := m.DB.Tx(req.Context(), func(tx *sql.Tx) error {
		if err := saveRule(req.Context(), tx, r, true); err != nil {
			return err
		}
		return m.audit(req.Context(), tx, "create", "alert_rule", r.ID, r.Type, r.Enabled, false, nil)
	}); err != nil {
		return err
	}
	m.inspectSource(req.Context(), &r, time.Now())
	m.wakeRules()
	return httpapi.WriteJSON(w, 201, r)
}
func (m *Module) updateRule(w http.ResponseWriter, req *http.Request) error {
	var p rulePatch
	if err := readBody(req, &p); err != nil {
		return err
	}
	if p == (rulePatch{}) {
		return apierr.BadRequest("至少提供一个修改字段")
	}
	ctx := req.Context()
	var watermark sql.NullInt64
	var baseline map[string]outcomeKey
	if p.Enabled != nil && *p.Enabled {
		before, err := getRule(ctx, m.DB, req.PathValue("id"))
		if err != nil {
			return err
		}
		watermark, baseline = m.outcomeBaseline(ctx, before.Type)
	}
	var r rule
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		var err error
		r, err = getRule(ctx, tx, req.PathValue("id"))
		if err != nil {
			return err
		}
		wasEnabled := r.Enabled
		if err = r.apply(p); err != nil {
			return err
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		if !now.After(r.UpdatedAt) {
			now = r.UpdatedAt.Add(time.Millisecond)
		}
		r.UpdatedAt = now
		if !wasEnabled && r.Enabled {
			r.EnabledAt = now
			r.OutcomeWatermark, r.OutcomeBaseline = watermark, baseline
		}
		if err = saveRule(ctx, tx, r, false); err != nil {
			return err
		}
		if p.Params != nil || p.ForSeconds != nil || !r.Enabled {
			if _, err := tx.ExecContext(ctx, `DELETE FROM alert_conditions WHERE rule_id=?`, r.ID); err != nil {
				return err
			}
		}
		if !r.Enabled {
			if err := retireRule(ctx, tx, r.ID, now); err != nil {
				return err
			}
		}
		return m.audit(ctx, tx, "update", "alert_rule", r.ID, r.Type, r.Enabled, false, p.fields())
	})
	if err != nil {
		return err
	}
	m.inspectSource(ctx, &r, time.Now())
	m.wakeRules()
	return httpapi.WriteJSON(w, 200, r)
}
func retireRule(ctx context.Context, q store.Querier, key string, now time.Time) error {
	if _, err := q.ExecContext(ctx, `UPDATE alert_deliveries SET status='failed',last_error='告警规则已停用或删除',next_attempt_at=NULL,lease_id=NULL,lease_until=NULL WHERE status='pending' AND event_id IN (SELECT id FROM alert_events WHERE rule_id=?)`, key); err != nil {
		return err
	}
	_, err := q.ExecContext(ctx, `UPDATE alert_events SET status='resolved',resolved_at=? WHERE rule_id=? AND status='firing'`, store.Millis(now), key)
	return err
}
func (m *Module) deleteRule(w http.ResponseWriter, req *http.Request) error {
	ctx := req.Context()
	key := req.PathValue("id")
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if err := retireRule(ctx, tx, key, time.Now()); err != nil {
			return err
		}
		r, err := getRule(ctx, tx, key)
		if err != nil {
			return err
		}
		if err := deleteOne(ctx, tx, `DELETE FROM alert_rules WHERE id=?`, key, "告警规则"); err != nil {
			return err
		}
		return m.audit(ctx, tx, "delete", "alert_rule", r.ID, r.Type, r.Enabled, false, nil)
	})
	if err != nil {
		return err
	}
	m.stateMu.Lock()
	delete(m.sources, key)
	m.stateMu.Unlock()
	w.WriteHeader(204)
	return nil
}
func (r rule) accepts(key string) bool {
	return len(r.Params.TargetIDs) == 0 || slices.Contains(r.Params.TargetIDs, key)
}

func hasIDPrefix(key, prefix string) bool {
	return strings.HasPrefix(key, prefix) && len(key) > len(prefix) && !strings.ContainsAny(key, "/ \t\r\n\x00")
}
func (p rulePatch) fields() []string {
	fields := []string{}
	for _, f := range []struct {
		name string
		set  bool
	}{{"name", p.Name != nil}, {"enabled", p.Enabled != nil}, {"channel_ids", p.ChannelIDs != nil}, {"params", p.Params != nil}, {"for_seconds", p.ForSeconds != nil}, {"cooldown_seconds", p.CooldownSeconds != nil}, {"notify_recovery", p.NotifyRecovery != nil}} {
		if f.set {
			fields = append(fields, f.name)
		}
	}
	return fields
}
