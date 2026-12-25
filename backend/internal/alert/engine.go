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
	name         string
	bad, unknown bool
	changedAt    int64
}
type snapshot struct {
	kinds  []string
	values map[conditionKey]condition
}

func newSnapshot(kinds ...string) snapshot { return snapshot{kinds, make(map[conditionKey]condition)} }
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
			return nil, nil
		}
		nodes, err := m.Nodes.List(ctx)
		if err != nil {
			return nil, err
		}
		s := newSnapshot("node")
		for _, n := range nodes {
			s.set("node", n.ID, n.Name, !n.Online, false)
		}
		return []snapshot{s}, nil
	case instanceDown:
		out := []snapshot{}
		var combined error
		if m.Instances != nil {
			items, err := m.Instances.List(ctx)
			if err != nil {
				combined = err
			} else {
				s := newSnapshot("instance")
				for _, i := range items {
					bad := i.DesiredState == protocol.DesiredRunning && (i.ActualState == "stopped" || i.ActualState == "failed")
					unknown := i.DesiredState == protocol.DesiredRunning && (i.ActualState == "unknown" || i.ActualState == "starting" || i.ActualState == "")
					s.set("instance", i.ID, i.Name, bad, unknown)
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
				for _, orphan := range items {
					if orphan.NodeID != "" && orphan.InstanceID != "" {
						s.set("orphan_instance", orphan.NodeID+"/"+orphan.InstanceID, orphan.InstanceID, true, false)
					}
				}
				out = append(out, s)
			}
		}
		return out, combined
	case tunnelError:
		if m.Tunnels == nil {
			return nil, nil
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
			return nil, nil
		}
		source, ok := m.Stats.(trafficClock)
		if !ok {
			return nil, nil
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
			threshold := *r.Params.TrafficBytes
			s.set(kind, key, key, total.BytesIn >= threshold || total.BytesOut >= threshold-total.BytesIn, false)
		}
		return []snapshot{s}, combined
	case loginFailed:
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
	case upgradeFailed, backupFailed:
		kind, source := "upgrade", m.Upgrades
		if r.Type == backupFailed {
			kind, source = "backup", m.Backups
		}
		if source == nil {
			return nil, nil
		} // Never mistake a missing reader for a healthy snapshot.
		outcomes, err := source(ctx)
		if err != nil {
			return nil, err
		}
		s := newSnapshot(kind)
		for _, outcome := range outcomes {
			failed := outcome.Status == "failed" || (kind == "upgrade" && outcome.Status == "rolled_back")
			s.set(kind, outcome.ID, outcome.ID, failed, !failed && outcome.Status != "succeeded")
		}
		return []snapshot{s}, nil
	case deployFailed:
		kind := "instance"
		s := newSnapshot(kind)
		rows, err := m.DB.QueryContext(ctx, `SELECT target_id,bad,changed_at FROM alert_signals WHERE rule_type=?`, r.Type)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var key string
			var bad bool
			var changedAt int64
			if err := rows.Scan(&key, &bad, &changedAt); err != nil {
				return nil, err
			}
			s.values[conditionKey{kind, key}] = condition{name: key, bad: bad, changedAt: changedAt}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return []snapshot{s}, nil
	}
	return nil, nil
}

func (m *Module) reconcile(ctx context.Context, now time.Time) error {
	rules, err := readRules(ctx, m.DB, "WHERE r.enabled=1")
	if err != nil {
		return err
	}
	for _, r := range rules {
		groups, err := m.snapshot(ctx, r, now)
		if err != nil && apierr.From(err).Status != 501 {
			m.warn("告警数据源暂不可用", r.Type)
		}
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
					s.values[k] = condition{}
				}
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
		}
		for key, c := range s.values {
			accepted := r.accepts(key.id)
			if key.kind == "orphan_instance" {
				accepted = accepted || r.accepts(c.name) || r.accepts(orphanInstanceID(key.id))
			}
			if !accepted {
				c.bad, c.unknown = false, false
			}
			if (!c.bad || c.unknown) && !previousKeys[key] {
				continue
			}
			if c.unknown { // Preserve firing incidents; an unknown period cannot qualify a new one.
				if _, err := tx.ExecContext(ctx, `DELETE FROM alert_conditions WHERE rule_id=? AND target_type=? AND target_id=?`, r.ID, key.kind, key.id); err != nil {
					return err
				}
				continue
			}
			var liveID, message string
			err := tx.QueryRowContext(ctx, `SELECT id,message FROM alert_events WHERE rule_id=? AND target_type=? AND target_id=? AND status='firing'`, r.ID, key.kind, key.id).Scan(&liveID, &message)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if !c.bad {
				if _, err := tx.ExecContext(ctx, `DELETE FROM alert_conditions WHERE rule_id=? AND target_type=? AND target_id=?`, r.ID, key.kind, key.id); err != nil {
					return err
				}
				if liveID == "" {
					continue
				}
				if _, err := tx.ExecContext(ctx, `UPDATE alert_events SET status='resolved',resolved_at=? WHERE id=?`, at, liveID); err != nil {
					return err
				}
				if r.NotifyRecovery {
					if err := enqueue(ctx, tx, r.ID, liveID, "resolved", at); err != nil {
						return err
					}
				}
				changed = append(changed, liveID)
				continue
			}
			if liveID != "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO alert_conditions(rule_id,target_type,target_id,since_at) VALUES(?,?,?,?) ON CONFLICT(rule_id,target_type,target_id) DO UPDATE SET since_at=max(since_at,?)`, r.ID, key.kind, key.id, at, min(c.changedAt, at)); err != nil {
				return err
			}
			var since int64
			var previous sql.NullInt64
			if err := tx.QueryRowContext(ctx, `SELECT since_at,(SELECT max(fired_at) FROM alert_events WHERE rule_id=? AND target_type=? AND target_id=?) FROM alert_conditions WHERE rule_id=? AND target_type=? AND target_id=?`, r.ID, key.kind, key.id, r.ID, key.kind, key.id).Scan(&since, &previous); err != nil {
				return err
			}
			if at-since < int64(r.ForSeconds)*1000 || (previous.Valid && at-previous.Int64 < int64(r.CooldownSeconds)*1000) {
				continue
			}
			newID := id.New(id.Alert)
			message = conditionMessage(r.Type, key, c)
			if _, err := tx.ExecContext(ctx, `INSERT INTO alert_events(id,rule_id,rule_type,target_type,target_id,target_name,status,message,fired_at) VALUES(?,?,?,?,?,?,'firing',?,?)`, newID, r.ID, r.Type, key.kind, key.id, c.name, message, at); err != nil {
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
	return fmt.Sprintf("%s：%s", prefix, name)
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
		// Preserve a recovery observation even if the following full snapshot
		// sees the node offline again. An observed reconnect resets debounce.
		_, err := m.DB.ExecContext(ctx, `DELETE FROM alert_conditions WHERE target_type='node' AND target_id=? AND since_at<=?`, e.EntityID, store.Millis(e.At))
		return err
	}
	if e.Topic != events.RevisionChanged {
		return nil
	}
	data, _ := e.Data.(map[string]any)
	status, _ := data["status"].(string)
	failed := status == "failed" || status == "rolled_back"
	healthy := status == "applied" || status == "synced"
	if e.EntityID == "" || (!failed && !healthy) {
		return nil
	}
	_, err := m.DB.ExecContext(ctx, `INSERT INTO alert_signals(rule_type,target_id,bad,changed_at,observed_at) VALUES(?,?,?,?,?)
 ON CONFLICT(rule_type,target_id) DO UPDATE SET bad=excluded.bad, observed_at=excluded.observed_at,
 changed_at=CASE WHEN excluded.bad<>bad THEN excluded.changed_at ELSE changed_at END WHERE excluded.observed_at>=observed_at`, deployFailed, e.EntityID, failed, store.Millis(e.At), store.Millis(e.At))
	return err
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
