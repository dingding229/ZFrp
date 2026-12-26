package alert

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/id"
	"github.com/dingding229/ZFrp/backend/internal/stats"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const reconcileInterval = 5 * time.Second

type conditionKey struct{ kind, id string }
type condition struct {
	name                 string
	bad, unknown         bool
	detail               string
	starting, recovering bool
	preservePending      bool
	historical           bool
}
type snapshot struct {
	kinds           []string
	values          map[conditionKey]condition
	missingUnknown  bool
	activeInstances map[string]bool
}

func newSnapshot(kinds ...string) snapshot {
	return snapshot{kinds: kinds, values: make(map[conditionKey]condition)}
}
func (s snapshot) set(kind, key, name string, bad, unknown bool) {
	if key != "" {
		s.values[conditionKey{kind, key}] = condition{name: name, bad: bad, unknown: unknown}
	}
}

// The stats service can expose its own aggregation calendar independently of alert.
type trafficClock interface {
	Location(context.Context) (*time.Location, error)
}

func (m *Module) snapshot(ctx context.Context, r rule, now time.Time) ([]snapshot, error) {
	switch r.Type {
	case nodeOffline:
		if m.Nodes == nil {
			return nil, errSourceMissing
		}
		nodes, err := m.Nodes.List(ctx)
		if err != nil {
			return nil, err
		}
		s := newSnapshot("node")
		for _, n := range nodes {
			m.stateMu.Lock()
			grace := !m.started.IsZero() && now.Before(m.started.Add(2*time.Minute))
			if n.Online && grace {
				m.seenOnline[n.ID] = true
			}
			if !grace {
				clear(m.seenOnline)
			}
			unknown := !n.Online && grace && !m.seenOnline[n.ID]
			m.stateMu.Unlock()
			s.set("node", n.ID, n.Name, !n.Online, unknown)
		}
		return []snapshot{s}, nil
	case instanceDown:
		out := []snapshot{}
		var combined error
		if m.Instances == nil {
			combined = errSourceMissing
		}
		if m.Instances != nil {
			items, err := m.Instances.List(ctx)
			if err != nil {
				combined = err
			} else {
				s := newSnapshot("instance")
				for _, i := range items {
					desired := i.DesiredState == protocol.DesiredRunning
					starting := desired && i.ActualState == "starting"
					s.values[conditionKey{"instance", i.ID}] = condition{name: i.Name, bad: desired && (starting || i.ActualState == "stopped" || i.ActualState == "failed"), unknown: desired && (i.ActualState == "unknown" || i.ActualState == ""), starting: starting, recovering: desired && i.ActualState == "running"}

				}
				out = append(out, s)
			}
		}
		if m.Orphans != nil {
			items, err := m.Orphans(ctx)
			if err != nil {
				combined = errors.Join(combined, err)
			} else {
				s := newSnapshot("orphan_instance")
				names := map[string]string{}
				for _, orphan := range items {
					if orphan.NodeID != "" && orphan.InstanceID != "" {
						name, ok := names[orphan.NodeID]
						if !ok {
							name = m.trafficName(ctx, "node", orphan.NodeID)
							names[orphan.NodeID] = name
						}
						s.values[conditionKey{"orphan_instance", orphan.NodeID + "/" + orphan.InstanceID}] = condition{name: orphan.InstanceID, bad: true, detail: "节点：" + name}
					}
				}
				out = append(out, s)
			}
		} else {
			combined = errors.Join(combined, errOrphanSource)
		}
		return out, combined
	case tunnelError:
		if m.Tunnels == nil {
			return nil, errSourceMissing
		}
		items, err := m.Tunnels.List(ctx)
		if err != nil {
			return nil, err
		}
		s := newSnapshot("tunnel")
		for _, t := range items {
			s.set("tunnel", t.ID, t.Name, t.Enabled && t.RuntimeStatus == "error", t.Enabled && (t.RuntimeStatus == "unknown" || t.RuntimeStatus == "offline" || t.RuntimeStatus == "waiting" || t.RuntimeStatus == ""))
		}
		return []snapshot{s}, nil
	case trafficThreshold:
		if m.Stats == nil || r.Params.TrafficBytes == nil {
			return nil, errSourceMissing
		}
		source, ok := m.Stats.(trafficClock)
		if !ok {
			return nil, errSourceMissing
		} // Run reports unconnected policy at startup.
		loc, err := source.Location(ctx)
		if err != nil {
			return nil, err
		}
		if loc == nil {
			return nil, errors.New("流量时区不可用")
		}
		year, month, day := now.In(loc).Date()
		if r.Params.TrafficPeriod == "month" {
			day = 1
		}
		date := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
		endDate := date.AddDate(0, 0, 1)
		if r.Params.TrafficPeriod == "month" {
			endDate = date.AddDate(0, 1, 0)
		}
		from, until := localBoundary(date, loc), localBoundary(endDate, loc)

		s := newSnapshot("traffic", "tunnel", "node", "frps")
		keys := r.Params.TargetIDs
		if len(keys) == 0 {
			keys = []string{"all"}
		}
		var combined error
		successful := 0
		for _, key := range keys {
			var scope stats.Scope
			kind := "traffic"
			switch {
			case key == "all":
			case strings.HasPrefix(key, "tun_"):
				kind = "tunnel"
				scope.TunnelID = key
			case strings.HasPrefix(key, "nod_"):
				kind = "node"
				scope.NodeID = key
			case strings.HasPrefix(key, "ins_"):
				kind = "frps"
				scope.FrpsID = key
			default:
				continue
			}
			total, err := m.Stats.Total(ctx, scope, from, until)
			if err != nil {
				s.set(kind, key, key, false, true)
				combined = errors.Join(combined, err)
				continue
			}
			successful++
			threshold := *r.Params.TrafficBytes
			period := "日"
			if r.Params.TrafficPeriod == "month" {
				period = "月"
			}
			// Report directions separately to avoid overflow when formatting their total.
			s.values[conditionKey{kind, key}] = condition{name: m.trafficName(ctx, kind, key), bad: total.BytesIn >= threshold || total.BytesOut >= threshold-total.BytesIn, detail: fmt.Sprintf("本%s入站 %d B，出站 %d B；合计阈值 %d B", period, total.BytesIn, total.BytesOut, threshold)}
		}
		if successful == 0 && combined != nil {
			return nil, combined
		}
		return []snapshot{s}, combined
	case loginFailed:
		if m.Bus == nil {
			return nil, errSourceMissing
		}
		s := newSnapshot("auth")
		minCount := 5
		if r.Params.FailureCount != nil {
			minCount = *r.Params.FailureCount
		}
		var n int64
		err := m.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(failures),0) FROM alert_login_buckets WHERE at_ms>? AND at_ms<=?`, store.Millis(now.Add(-10*time.Minute)), store.Millis(now)).Scan(&n)
		if err != nil {
			return nil, err
		}
		s.set("auth", "panel", "面板", n >= int64(minCount), false)
		return []snapshot{s}, nil
	case deployFailed:
		if m.Deployments == nil {
			return nil, errSourceMissing
		}
		reports, err := m.Deployments(ctx)
		if err != nil {
			return nil, err
		}
		s := newSnapshot("instance")
		for _, r := range reports {
			if r.InstanceID == "" {
				continue
			}
			c := condition{name: r.Name, bad: r.State == "failed", unknown: r.State != "failed" && r.State != "succeeded", preservePending: r.State == "pending"}
			if c.name == "" {
				c.name = r.InstanceID
			}
			if !r.At.IsZero() {
				c.detail = "结果时间：" + r.At.UTC().Format(time.RFC3339)
			}
			s.values[conditionKey{"instance", r.InstanceID}] = c
		}
		return []snapshot{s}, nil
	case upgradeFailed, backupFailed:
		kind, source := "upgrade", m.Upgrades
		if r.Type == backupFailed {
			kind, source = "backup", m.Backups
		}
		if source == nil {
			return nil, errSourceMissing
		}
		outcomes, err := source(ctx)
		if err != nil {
			return nil, err
		}
		s := newSnapshot(kind)
		s.missingUnknown = true
		if kind == "upgrade" {
			if m.Instances == nil {
				return nil, errSourceMissing
			}
			instances, err := m.Instances.List(ctx)
			if err != nil {
				return nil, err
			}
			s.activeInstances = make(map[string]bool, len(instances))
			for _, i := range instances {
				s.activeInstances[i.ID] = true
			}
		}
		malformed := 0
		latest := make(map[string]Outcome)
		for _, o := range outcomes {
			// Older O4 readers emitted parent jobs. A partial job (or any
			// result without an instance) is not an instance outcome.
			if kind == "upgrade" && (o.InstanceID == "" || o.Status == "partial") {
				malformed++
				continue
			}
			if !terminalOutcome(o.Status) {
				continue
			}
			key := o.InstanceID
			if kind == "backup" {
				key = "panel"
			}
			if key == "" || o.ID == "" || o.FinishedAt.IsZero() {
				malformed++
				continue
			}
			if s.activeInstances != nil && !s.activeInstances[key] {
				continue
			}
			prev, ok := latest[key]
			if !ok || laterOutcome(o, prev) {
				latest[key] = o
			}
		}
		for key, o := range latest {
			name := o.Name
			if kind == "backup" {
				name = "面板备份"
			}
			if name == "" && m.Instances != nil {
				if i, err := m.Instances.Get(ctx, key); err == nil {
					name = i.Name
				}
			}
			if name == "" {
				name = key
			}
			s.values[conditionKey{kind, key}] = condition{name: name, bad: o.Status == "failed" || o.Status == "rolled_back", historical: historicalOutcome(key, o, r)}
		}
		if malformed > 0 {
			err := errors.New("告警结果缺少实例 ID 或结束时间")
			if len(latest) == 0 {
				return nil, err
			}
			return []snapshot{s}, err
		}
		return []snapshot{s}, nil
	}
	return nil, errSourceMissing
}

func (m *Module) reconcile(ctx context.Context, now time.Time) error {
	rules, err := readRules(ctx, m.DB, "WHERE r.enabled=1")
	if err != nil {
		return err
	}
	for _, r := range rules {
		groups := m.inspectSource(ctx, &r, now)
		for _, s := range groups {
			if err := m.applySnapshot(ctx, r, s, now); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *Module) applySnapshot(ctx context.Context, r rule, s snapshot, now time.Time) error {
	var changed []string
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		current, err := getRule(ctx, tx, r.ID)
		if err != nil {
			if apierr.From(err).Status != 404 {
				return err
			}
			return nil
		}
		// Rules may be changed while a source is being read. Drop stale observations.
		if !current.Enabled || !current.UpdatedAt.Equal(r.UpdatedAt) {
			return nil
		}
		at := store.Millis(now)
		previousKeys := make(map[conditionKey]bool)
		observed := make(map[conditionKey]struct{}, len(s.values))
		for key := range s.values {
			observed[key] = struct{}{}
		}
		for _, kind := range s.kinds {
			rows, err := tx.QueryContext(ctx, `SELECT target_id FROM alert_conditions WHERE rule_id=? AND target_type=? UNION SELECT target_id FROM alert_events WHERE rule_id=? AND target_type=? AND status='firing'`, r.ID, kind, r.ID, kind)
			if err != nil {
				return err
			}
			for rows.Next() {
				var key string
				if err := rows.Scan(&key); err != nil {
					rows.Close()
					return err
				}
				k := conditionKey{kind, key}
				previousKeys[k] = true
				if _, ok := s.values[k]; !ok {
					s.values[k] = condition{unknown: s.missingUnknown && (s.activeInstances == nil || s.activeInstances[key])}
				}
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
		}
		for key, c := range s.values {
			_, present := observed[key]
			accepted := r.accepts(key.id) || (key.kind == "orphan_instance" && r.accepts(orphanInstanceID(key.id)))
			if !accepted {
				c.bad, c.unknown, c.recovering = false, false, false
			}
			if !previousKeys[key] && (!c.bad || c.unknown || c.historical) {
				continue
			}
			args := []any{r.ID, key.kind, key.id}
			var liveID string
			err := tx.QueryRowContext(ctx, `SELECT id FROM alert_events WHERE rule_id=? AND target_type=? AND target_id=? AND status='firing'`, args...).Scan(&liveID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if c.unknown {
				if liveID != "" || c.preservePending {
					if _, err := tx.ExecContext(ctx, `UPDATE alert_conditions SET healthy_since=NULL WHERE rule_id=? AND target_type=? AND target_id=?`, args...); err != nil {
						return err
					}
				} else if _, err := tx.ExecContext(ctx, `DELETE FROM alert_conditions WHERE rule_id=? AND target_type=? AND target_id=?`, args...); err != nil {
					return err
				}
				continue
			}
			if !c.bad {
				if c.recovering && previousKeys[key] {
					if _, err := tx.ExecContext(ctx, `INSERT INTO alert_conditions(rule_id,target_type,target_id,since_at,healthy_since) VALUES(?,?,?,?,?) ON CONFLICT(rule_id,target_type,target_id) DO UPDATE SET healthy_since=CASE WHEN healthy_since IS NULL OR healthy_since>? THEN excluded.healthy_since ELSE healthy_since END`, r.ID, key.kind, key.id, at, at, at); err != nil {
						return err
					}
					var stable int64
					if err := tx.QueryRowContext(ctx, `SELECT healthy_since FROM alert_conditions WHERE rule_id=? AND target_type=? AND target_id=?`, args...).Scan(&stable); err != nil {
						return err
					}
					if at-stable < 15000 {
						continue
					}
				}
				if _, err := tx.ExecContext(ctx, `DELETE FROM alert_conditions WHERE rule_id=? AND target_type=? AND target_id=?`, args...); err != nil {
					return err
				}
				if liveID == "" {
					continue
				}
				if _, err := tx.ExecContext(ctx, `UPDATE alert_events SET status='resolved',resolved_at=max(fired_at,?) WHERE id=?`, at, liveID); err != nil {
					return err
				}
				if !present && key.kind == "orphan_instance" && accepted {
					present = true
				} // authoritative disappearance is removal/absence from the agent report.
				if !accepted || !present {
					if err := cancelUnsent(ctx, tx, liveID, "对象已删除或不再监控"); err != nil {
						return err
					}
				} else if r.NotifyRecovery {
					if err := enqueue(ctx, tx, r.ID, liveID, "resolved", at); err != nil {
						return err
					}
				}
				changed = append(changed, liveID)
				continue
			}
			if c.historical && !previousKeys[key] {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO alert_conditions(rule_id,target_type,target_id,since_at,confirmed) VALUES(?,?,?,?,?) ON CONFLICT(rule_id,target_type,target_id) DO UPDATE SET since_at=min(since_at,excluded.since_at),healthy_since=NULL,confirmed=max(confirmed,excluded.confirmed)`, r.ID, key.kind, key.id, at, !c.starting); err != nil {
				return err
			}
			if liveID != "" {
				continue
			}
			var since int64
			var confirmed bool
			var previous sql.NullInt64
			if err := tx.QueryRowContext(ctx, `SELECT since_at,confirmed,(SELECT max(fired_at) FROM alert_events WHERE rule_id=? AND target_type=? AND target_id=? AND fired_at>=? AND fired_at<=?) FROM alert_conditions WHERE rule_id=? AND target_type=? AND target_id=?`, r.ID, key.kind, key.id, min(at, store.Millis(r.EnabledAt)), at, r.ID, key.kind, key.id).Scan(&since, &confirmed, &previous); err != nil {
				return err
			}
			delay := int64(r.ForSeconds) * 1000
			if !confirmed {
				delay = max(delay, 120000)
			}
			if at-since < delay || (previous.Valid && at-previous.Int64 < int64(r.CooldownSeconds)*1000) {
				continue
			}
			newID := id.New(id.Alert)
			message := conditionMessage(r.Type, key, c)
			if _, err := tx.ExecContext(ctx, `INSERT INTO alert_events(id,rule_id,rule_type,target_type,target_id,target_name,status,message,fired_at,rule_name) VALUES(?,?,?,?,?,?,'firing',?,?,?)`, newID, r.ID, r.Type, key.kind, key.id, c.name, message, at, r.Name); err != nil {
				return err
			}
			if err := enqueue(ctx, tx, r.ID, newID, "firing", at); err != nil {
				return err
			}
			changed = append(changed, newID)
		}
		return nil
	})
	if err == nil && m.Bus != nil {
		for _, key := range changed {
			m.Bus.Publish(events.AlertChanged, key, nil)
		}
	}
	return err
}
func orphanInstanceID(key string) string { _, v, _ := strings.Cut(key, "/"); return v }
func conditionMessage(ruleType string, key conditionKey, c condition) string {
	name := c.name
	if name == "" {
		name = key.id
	}
	prefix := map[string]string{nodeOffline: "设备离线", instanceDown: "frps/frpc 实例未运行", tunnelError: "隧道异常", deployFailed: "配置下发失败", upgradeFailed: "升级失败", trafficThreshold: "流量达到阈值", loginFailed: "10 分钟内登录失败次数达到阈值", backupFailed: "备份失败"}[ruleType]
	if key.kind == "orphan_instance" {
		prefix = "发现未记录的实例"
	}
	result := fmt.Sprintf("%s：%s", prefix, name)
	if c.detail != "" {
		result += "（" + c.detail + "）"
	}
	return result
}

// LoginFailed has no source identity by design (S1); the global rolling window
// counts actual failed checks only, never 429, MFA challenges or overload.
func (m *Module) recordSignal(ctx context.Context, e events.Event, now time.Time) error {
	if e.At.IsZero() {
		e.At = now
	}
	if e.Topic == events.LoginFailed {
		if !e.At.After(now.Add(-10*time.Minute)) || e.At.After(now) {
			return nil
		}
		_, err := m.DB.ExecContext(ctx, `INSERT INTO alert_login_buckets(at_ms,failures) VALUES(?,1) ON CONFLICT(at_ms) DO UPDATE SET failures=failures+1`, store.Millis(e.At))
		return err
	}
	if e.Topic == events.NodeChanged {
		data, _ := e.Data.(map[string]any)
		online, _ := data["online"].(bool)
		if !online || e.EntityID == "" {
			return nil
		}
		m.stateMu.Lock()
		if !m.started.IsZero() && now.Before(m.started.Add(2*time.Minute)) {
			m.seenOnline[e.EntityID] = true
		}
		m.stateMu.Unlock()
		_, err := m.DB.ExecContext(ctx, `DELETE FROM alert_conditions WHERE target_type='node' AND target_id=? AND since_at<=? AND rule_id IN (SELECT id FROM alert_rules WHERE type='node_offline')`, e.EntityID, store.Millis(e.At))
		return err
	}
	return nil
}

// localBoundary takes a UTC date label and finds its earliest local boundary.
// Using zone intervals also handles repeated or nonexistent local midnights.
func localBoundary(date time.Time, loc *time.Location) time.Time {
	for cursor, limit := date.Add(-48*time.Hour), date.Add(48*time.Hour); cursor.Before(limit); {
		local := cursor.In(loc)
		_, offset := local.Zone()
		_, end := local.ZoneBounds()
		candidate := date.Add(-time.Duration(offset) * time.Second)
		if candidate.Before(cursor) {
			candidate = cursor
		}
		if end.IsZero() || candidate.Before(end) {
			return candidate
		}
		cursor = end
	}
	return date
}

func (m *Module) trafficName(ctx context.Context, kind, key string) string {
	switch kind {
	case "traffic":
		return "全局流量"
	case "node":
		if m.Nodes != nil {
			if n, err := m.Nodes.Get(ctx, key); err == nil && n.Name != "" {
				return n.Name
			}
		}
	case "frps":
		if m.Instances != nil {
			if i, err := m.Instances.Get(ctx, key); err == nil && i.Name != "" {
				return i.Name
			}
		}
	case "tunnel":
		if m.Tunnels != nil {
			if ts, err := m.Tunnels.Lookup(ctx, []string{key}); err == nil && ts[key].Name != "" {
				return ts[key].Name
			}
		}
	}
	return key
}

func laterOutcome(a, b Outcome) bool {
	if a.Sequence != 0 && b.Sequence != 0 && a.Sequence != b.Sequence {
		return a.Sequence > b.Sequence
	}
	return a.FinishedAt.After(b.FinishedAt) || (a.FinishedAt.Equal(b.FinishedAt) && a.ID > b.ID)
}

func historicalOutcome(key string, o Outcome, r rule) bool {
	if r.Type == backupFailed && r.OutcomeWatermark.Valid && o.Sequence > 0 {
		return o.Sequence <= r.OutcomeWatermark.Int64
	}
	if r.OutcomeBaseline != nil {
		baseline, ok := r.OutcomeBaseline[key]
		return ok && baseline == keyForOutcome(o)
	}
	return o.FinishedAt.Before(r.EnabledAt)
}
