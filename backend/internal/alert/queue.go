package alert

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/id"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const (
	deliveryLease        = 45 * time.Second
	deliveryHorizon      = 24 * time.Hour
	batchWindow          = 5 * time.Second
	maxBatch             = 20
	maxDigest            = 200
	channelProbeInterval = 15 * time.Minute
	deliveryRefusalLimit = 3
	maxRefusalBackoff    = 2 * time.Hour
)

func enqueue(ctx context.Context, q store.Querier, ruleID, eventID, kind string, at int64) error {
	var due = at
	if kind == "firing" {
		var typ string
		if err := q.QueryRowContext(ctx, `SELECT rule_type FROM alert_events WHERE id=?`, eventID).Scan(&typ); err != nil {
			return err
		}
		if typ == nodeOffline || typ == tunnelError {
			due += batchWindow.Milliseconds()
		}
		_, err := q.ExecContext(ctx, `INSERT INTO alert_deliveries(id,event_id,channel_id,channel_name,kind,status,next_attempt_at,created_at) SELECT 'dlv_'||lower(hex(randomblob(16))),?,c.id,c.name,'firing','pending',?,? FROM alert_rule_channels rc JOIN alert_channels c ON c.id=rc.channel_id WHERE rc.rule_id=? AND c.enabled=1 ON CONFLICT DO NOTHING`, eventID, due, at, ruleID)
		return err
	}
	// Keep a recovery placeholder even before SMTP finishes. A normal firing
	// result can assign its exact accepted recipients; a later combined
	// firing may cancel only a placeholder with no confirmed receipts.
	_, err := q.ExecContext(ctx, `INSERT INTO alert_deliveries(id,event_id,channel_id,channel_name,kind,status,next_attempt_at,created_at,smtp_remaining,smtp_revision)
 SELECT 'dlv_'||lower(hex(randomblob(16))),?,c.id,c.name,'resolved','pending',?,?,
 CASE WHEN d.smtp_revision=c.config_revision THEN d.smtp_delivered END,
 CASE WHEN d.smtp_delivered IS NOT NULL AND d.smtp_revision=c.config_revision THEN d.smtp_revision END
 FROM alert_deliveries d JOIN alert_channels c ON c.id=d.channel_id WHERE d.event_id=? AND d.kind='firing' AND c.enabled=1
 AND (d.status IN ('sent','pending') OR (d.smtp_delivered IS NOT NULL AND d.smtp_revision=c.config_revision)) ON CONFLICT DO NOTHING`, eventID, due+batchWindow.Milliseconds(), at, eventID)
	return err
}
func cancelUnsent(ctx context.Context, q store.Querier, key, reason string) error {
	_, err := q.ExecContext(ctx, `UPDATE alert_deliveries SET status='failed',last_error=?,next_attempt_at=NULL,lease_id=NULL,lease_until=NULL WHERE event_id=? AND status='pending'`, reason, key)
	return err
}

type deliveryRow struct {
	key, eventID, channel string
	batch                 sql.NullString
	payload               notification
	attempts              int
	created               int64
	digest, forceSingle   bool
	combined              bool
	targetName            string
	firedAt               int64
	remaining, delivered  sql.NullString
	refusalBaseline       sql.NullInt64
	refusals              int
	smtpRevision          sql.NullInt64
	configRevision        int64
}
type job struct {
	rows                []deliveryRow
	key, channel, lease string
	payload             notification
	updated             int64
	attempts            int
	digested            bool
}

const dueFilter = `d.status='pending' AND (d.next_attempt_at<=:now OR d.next_attempt_at>:maxretry OR d.created_at>:now)
 AND (d.lease_until IS NULL OR d.lease_until<=:now OR d.lease_until>:maxlease)
 AND (c.pause_until IS NULL OR c.pause_until<=:now OR c.pause_until>:maxpause OR c.pause_started_at>:now)
 AND (c.probe_until IS NULL OR c.probe_until<=:now OR c.probe_until>:maxprobe OR c.probe_started_at>:now)
 AND NOT EXISTS(SELECT 1 FROM alert_deliveries b WHERE b.channel_id=d.channel_id AND b.status='pending' AND b.lease_until>:now AND b.lease_until<=:maxlease)
 AND (d.kind='firing' OR d.smtp_remaining IS NOT NULL OR NOT EXISTS(SELECT 1 FROM alert_deliveries f WHERE f.event_id=d.event_id AND f.channel_id=d.channel_id AND f.kind='firing' AND f.status='pending'))`
const dueJoin = ` FROM alert_deliveries d JOIN alert_channels c ON d.channel_id=c.id JOIN alert_events e ON e.id=d.event_id WHERE `
const dueCols = `d.id,d.event_id,d.channel_id,d.batch_id,d.kind,d.attempts,d.created_at,e.rule_type,e.target_type,e.target_id,e.message,e.rule_name,e.fired_at,e.resolved_at,c.updated_at,e.target_name,d.is_digest,d.smtp_remaining,d.smtp_revision,c.config_revision,d.smtp_delivered,d.refusal_success_count,d.refusal_rounds,d.force_single,
 (SELECT f.status FROM alert_deliveries f WHERE f.event_id=d.event_id AND f.channel_id=d.channel_id AND f.kind='firing')`

func readDue(scan func(...any) error) (deliveryRow, int64, error) {
	var d deliveryRow
	var updated, fired int64
	var resolved sql.NullInt64
	var firing sql.NullString
	var name string
	err := scan(&d.key, &d.eventID, &d.channel, &d.batch, &d.payload.Kind, &d.attempts, &d.created, &d.payload.RuleType, &d.payload.TargetType, &d.payload.TargetID, &d.payload.Message, &name, &fired, &resolved, &updated, &d.targetName, &d.digest, &d.remaining, &d.smtpRevision, &d.configRevision, &d.delivered, &d.refusalBaseline, &d.refusals, &d.forceSingle, &firing)
	if err != nil {
		return d, 0, err
	}
	d.payload.ID = d.key
	d.firedAt = fired
	d.combined = d.payload.Kind == "firing" && resolved.Valid
	if d.combined {
		d.payload.Message = "发生过告警（现已恢复）：" + d.payload.Message
		d.payload.Message += "\n恢复时间：" + store.FromMillis(resolved.Int64).Format(time.RFC3339)
	}
	if d.payload.Kind == "resolved" {
		if d.payload.TargetType == "orphan_instance" && (firing.String == "sent" || d.remaining.Valid) {
			d.payload.Message = "未记录实例已移除或不再上报：" + d.payload.Message
		} else if firing.String == "sent" || d.remaining.Valid {
			d.payload.Message = "已恢复：" + d.payload.Message
		} else {
			d.payload.Message = "此前发生且未送达的告警现已恢复：" + d.payload.Message
		}
		if resolved.Valid {
			d.payload.Message += "\n恢复时间：" + store.FromMillis(resolved.Int64).Format(time.RFC3339)
		}
	}
	if name != "" {
		d.payload.Message += "\n规则：" + name
	}
	if name != "" || d.combined {
		d.payload.Message += "\n触发时间：" + store.FromMillis(fired).Format(time.RFC3339)
	}
	return d, updated, nil
}
func (m *Module) claim(ctx context.Context) (job, error) { return m.claimWithClock(ctx, time.Now) }

func deliveryClockArgs(at int64) []any {
	return []any{sql.Named("now", at), sql.Named("maxlease", at+deliveryLease.Milliseconds()), sql.Named("maxpause", at+deliveryHorizon.Milliseconds()), sql.Named("maxretry", at+maxRefusalBackoff.Milliseconds()), sql.Named("maxprobe", at+channelProbeInterval.Milliseconds()), sql.Named("expired", at-deliveryHorizon.Milliseconds())}
}
func (m *Module) claimWithClock(ctx context.Context, clock func() time.Time) (job, error) {
	var j job
	optimistic := deliveryClockArgs(store.Millis(clock()))
	// Empty workers don't take the reserved writer lock; the transaction below
	// rechecks eligibility before acquiring any lease.
	var ready bool
	if err := m.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1`+dueJoin+dueFilter+`)`, optimistic...).Scan(&ready); err != nil || !ready {
		return j, err
	}
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		// Sample under the writer lock. A newer claim or pause can commit
		// between the read-only hint and acquisition of this transaction.
		at := store.Millis(clock())
		args := deliveryClockArgs(at)
		d, updated, err := readDue(tx.QueryRowContext(ctx, `SELECT `+dueCols+dueJoin+dueFilter+` ORDER BY c.config_blocked, d.attempts,d.next_attempt_at,d.created_at,d.id LIMIT 1`, args...).Scan)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		j = job{rows: []deliveryRow{d}, key: d.key, channel: d.channel, lease: id.New(id.Delivery), updated: updated, attempts: d.attempts}
		digest := !d.forceSingle && (d.digest || d.created <= at-deliveryHorizon.Milliseconds())
		j.digested = digest
		batch, batchExists := d.batch.String, d.batch.Valid
		if !d.forceSingle && (digest || d.payload.RuleType == nodeOffline || d.payload.RuleType == tunnelError || d.payload.Kind == "resolved") {
			suffix := ` AND d.channel_id=:channel AND d.id<>:key AND d.force_single=0 AND d.smtp_remaining IS :remaining AND d.smtp_revision IS :revision`
			args = append(args, sql.Named("channel", d.channel), sql.Named("key", d.key), sql.Named("remaining", d.remaining), sql.Named("revision", d.smtpRevision))
			filter := dueFilter
			limit := maxBatch
			switch {
			case digest:
				limit = maxDigest
				if d.digest && batchExists {
					suffix += ` AND d.batch_id=:batch`
					args = append(args, sql.Named("batch", batch))
				} else {
					suffix += ` AND d.created_at<=:expired AND d.is_digest=0`
					batch, batchExists = id.New(id.Delivery), true
				}
			case batchExists:
				suffix += ` AND d.batch_id=:batch`
				args = append(args, sql.Named("batch", batch))
			case d.attempts == 0:
				// A short window groups bursts, but never advances an explicit
				// retry or includes a newer class of notification in a retry.
				suffix += ` AND d.batch_id IS NULL AND d.attempts=0 AND d.kind=:kind AND e.rule_type=:typ AND d.created_at BETWEEN :low AND :high`
				args = append(args, sql.Named("kind", d.payload.Kind), sql.Named("typ", d.payload.RuleType), sql.Named("low", d.created-batchWindow.Milliseconds()), sql.Named("high", min(at, d.created+batchWindow.Milliseconds())))
				filter = strings.Replace(filter, "(d.next_attempt_at<=:now OR d.next_attempt_at>:maxretry OR d.created_at>:now)", "(:maxretry>=:now)", 1)
			default:
				limit = 1
			}
			if limit > 1 {
				rows, err := tx.QueryContext(ctx, `SELECT `+dueCols+dueJoin+filter+suffix+` ORDER BY d.id LIMIT :batchLimit`, append(args, sql.Named("batchLimit", limit-1))...)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					row, _, err := readDue(rows.Scan)
					if err != nil {
						return err
					}
					j.rows = append(j.rows, row)
				}
				if err := rows.Err(); err != nil {
					return err
				}
				rows.Close()
			}
			if !batchExists && len(j.rows) > 1 {
				batch, batchExists = d.key, true
			}
		}
		for i := range j.rows {
			if _, err := tx.ExecContext(ctx, `UPDATE alert_deliveries SET lease_id=?,lease_until=?,batch_id=?,is_digest=?,created_at=min(created_at,?) WHERE id=?`, j.lease, at+deliveryLease.Milliseconds(), sql.NullString{String: batch, Valid: batchExists}, digest, at, j.rows[i].key); err != nil {
				return err
			}
			j.rows[i].created = min(j.rows[i].created, at)
			j.rows[i].batch = sql.NullString{String: batch, Valid: batchExists}
			j.rows[i].digest = digest
		}
		j.payload = d.payload
		if batchExists {
			j.payload.ID = batch
		}
		if digest || len(j.rows) > 1 {
			j.payload = batchNotification(j.payload.ID, j.rows, digest)
		}
		if d.remaining.Valid && d.smtpRevision.Valid && d.smtpRevision.Int64 == d.configRevision {
			if err := json.Unmarshal([]byte(d.remaining.String), &j.payload.recipients); err != nil || len(j.payload.recipients) == 0 {
				return errors.New("邮件待重试收件人索引无效")
			}
		}
		return nil
	})
	return j, err
}
func batchNotification(key string, rows []deliveryRow, digest bool) notification {
	var body strings.Builder
	first := rows[0].payload
	label := "告警摘要"
	if first.Kind == "resolved" {
		label = "恢复摘要"
	} else if first.RuleType == nodeOffline {
		label = "设备离线摘要"
	} else if first.RuleType == tunnelError {
		label = "隧道异常摘要"
	}
	if digest {
		label = "积压超过 24 小时的通知摘要"
	}
	fmt.Fprintf(&body, "%s：总计 %d 条\n", label, len(rows))
	objects := []notificationTarget{}
	shown := 0
	for _, r := range rows {
		if r.payload.TargetID != "" {
			objects = append(objects, notificationTarget{r.payload.TargetType, r.payload.TargetID, r.payload.Kind})
		}
		name := r.targetName
		if name == "" {
			name = r.payload.TargetID
		}
		if name == "" {
			name = r.payload.Message
		}
		state := "触发"
		if r.combined {
			state = "曾触发，已恢复"
		}
		if r.payload.Kind == "resolved" {
			state = "恢复"
		}
		when := ""
		if r.combined {
			when = "，发生于 " + store.FromMillis(r.firedAt).Format(time.RFC3339)
		}
		line := fmt.Sprintf("• %s（%s%s）\n", clipText(name, 48), state, when)
		if body.Len()+len(line) <= 3600 && shown < 20 {
			body.WriteString(line)
			shown++
		}
	}
	if shown < len(rows) {
		fmt.Fprintf(&body, "已省略 %d 条，请在面板查看。", len(rows)-shown)
	}
	kind, typ := first.Kind, first.RuleType
	if digest {
		kind, typ = "digest", ""
	}
	if !digest {
		for _, r := range rows {
			if r.combined {
				fmt.Fprint(&body, "\n标为已恢复的对象曾触发告警，首次通知延迟送达。")
				break
			}
		}
	}
	return notification{ID: key, Kind: kind, RuleType: typ, Message: body.String(), Targets: objects}
}
func clipText(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
func retryAfter(attempt int) time.Duration {
	return min(15*time.Minute, time.Duration(1<<min(10, max(0, attempt-1)))*5*time.Second)
}

// Keep the channel's probe cadence independent of an individual payload's
// clock. Persistent refusal cannot rapidly accumulate rounds on one message.
func refusalBackoff(attempt int) time.Duration {
	return min(maxRefusalBackoff, time.Duration(1<<min(3, max(0, attempt-1)))*channelProbeInterval)
}

// A successful peer can confirm only the most recent refusal. If more
// messages were rejected before this success, the earlier ones may simply
// have been caught in the same outage. Credit at most one round here, at
// actual success, never when a new rejection is being written. A failing channel probe does not
// nominate a payload: rejection while degraded is not isolated evidence.
func confirmRefusal(ctx context.Context, tx *sql.Tx, j job, at, previousSuccesses int64) error {
	var reason string
	err := tx.QueryRowContext(ctx, `UPDATE alert_deliveries SET refusal_rounds=refusal_rounds+1,refusal_success_count=NULL,
 status=CASE WHEN refusal_rounds+1>=? THEN 'failed' ELSE status END,
 next_attempt_at=CASE WHEN refusal_rounds+1>=? THEN NULL ELSE next_attempt_at END,
 last_error=CASE WHEN refusal_rounds+1>=? THEN '同一渠道可送达其他通知，此通知多次被拒：'||last_error ELSE last_error END
 WHERE id=(SELECT last_refused_delivery FROM alert_channels WHERE id=? AND updated_at=?)
 AND status='pending' AND lease_id IS NULL AND refusal_success_count<=? RETURNING CASE WHEN status='failed' THEN last_error ELSE '' END`,
		deliveryRefusalLimit, deliveryRefusalLimit, deliveryRefusalLimit, j.channel, j.updated, previousSuccesses).Scan(&reason)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if reason == "" {
		return nil
	}
	// This only records the diagnostic. Normal success handling owns the probe gate.
	_, err = tx.ExecContext(ctx, `UPDATE alert_channels SET last_error=?,last_error_at=?,error_sticky=1 WHERE id=? AND updated_at=?`, reason, at, j.channel, j.updated)
	return err
}

func (m *Module) saveChannelResult(ctx context.Context, q store.Querier, key string, version int64, result *deliveryError, now time.Time, manual bool) error {
	if result != nil && (result.class == deliveryCanceled || result.class == deliveryBlocked) {
		return nil
	}
	at := store.Millis(now)
	probe := at + channelProbeInterval.Milliseconds()
	if result == nil || result.class == deliveryPartial || result.class == deliveryPartialRetry {
		text := ""
		var errorAt any
		if result != nil {
			text = result.message
			errorAt = at
		}
		_, err := q.ExecContext(ctx, `UPDATE alert_channels SET last_error=CASE WHEN error_sticky=1 AND NOT ? THEN last_error ELSE ? END,last_error_at=CASE WHEN error_sticky=1 AND NOT ? THEN last_error_at ELSE ? END,error_sticky=CASE WHEN ? THEN 0 ELSE error_sticky END,success_count=success_count+?,config_blocked=0,probe_until=NULL,probe_started_at=NULL,last_refused_delivery=NULL WHERE id=? AND updated_at=?`, manual, text, manual, errorAt, manual, !manual, key, version)
		return err
	}
	if result.class == deliveryRate {
		pause := store.Millis(now.Add(result.delay))
		_, err := q.ExecContext(ctx, `UPDATE alert_channels SET last_error=?,last_error_at=?,error_sticky=0,pause_until=max(CASE WHEN pause_started_at>? THEN 0 ELSE COALESCE(pause_until,0) END,?),pause_started_at=?,probe_until=CASE WHEN config_blocked=1 THEN ? ELSE probe_until END,probe_started_at=CASE WHEN config_blocked=1 THEN ? ELSE probe_started_at END WHERE id=? AND updated_at=?`, result.message, at, at, pause, at, probe, at, key, version)
		return err
	}
	if result.class == deliveryConfig {
		_, err := q.ExecContext(ctx, `UPDATE alert_channels SET last_error=?,last_error_at=?,error_sticky=0,config_blocked=1,probe_until=?,probe_started_at=? WHERE id=? AND updated_at=?`, result.message, at, probe, at, key, version)
		return err
	}
	// A message-specific rejection never affects a healthy channel. If already
	// degraded, it is not proof of recovery; keep probes spaced out.
	if result.class == deliveryMessage {
		_, err := q.ExecContext(ctx, `UPDATE alert_channels SET probe_until=?,probe_started_at=? WHERE id=? AND updated_at=? AND config_blocked=1`, probe, at, key, version)
		return err
	}
	_, err := q.ExecContext(ctx, `UPDATE alert_channels SET last_error=?,last_error_at=?,error_sticky=0,probe_until=CASE WHEN config_blocked=1 THEN ? ELSE probe_until END,probe_started_at=CASE WHEN config_blocked=1 THEN ? ELSE probe_started_at END WHERE id=? AND updated_at=?`, result.message, at, probe, at, key, version)
	return err
}
func (m *Module) finish(ctx context.Context, j job, now time.Time, result *deliveryError) error {
	if len(j.rows) == 0 {
		return nil
	}
	at := store.Millis(now)
	return m.DB.Tx(ctx, func(tx *sql.Tx) error {
		fenced := false
		var candidate any
		split := result != nil && (result.class == deliveryConfig || result.class == deliveryMessage) && (j.digested || len(j.rows) > 1)
		accepted := result == nil || result.class == deliveryPartial || result.class == deliveryPartialRetry
		var successes int64
		var channelWasDegraded bool
		if err := tx.QueryRowContext(ctx, `SELECT success_count,config_blocked FROM alert_channels WHERE id=?`, j.channel).Scan(&successes, &channelWasDegraded); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		for _, r := range j.rows {
			status, reason := "sent", ""
			attempt := r.attempts + 1
			var next, sent any = nil, at
			if result != nil {
				reason = result.message
				switch result.class {
				case deliveryPartial: // accepted recipients must not get duplicate mail
				case deliveryMessage, deliveryBlocked:
					status, sent = "failed", nil
					if result.class == deliveryBlocked {
						attempt--
					}
				case deliveryCanceled:
					status, sent, next = "pending", nil, at
					attempt--
					reason = ""
				default:
					status, sent = "pending", nil
					delay := retryAfter(attempt)
					if result.class == deliveryRate {
						attempt--
						delay = 0
					}
					if result.class == deliveryConfig {
						delay = refusalBackoff(attempt)
					}
					next = at + delay.Milliseconds()
					deadline := r.created + deliveryHorizon.Milliseconds()
					if result.class != deliveryConfig && !j.digested && at < deadline {
						next = min(next.(int64), deadline)
					}

				}
			}
			baseline, refusals, batch, isDigest, forceSingle := r.refusalBaseline, r.refusals, r.batch, r.digest, r.forceSingle
			if split {
				// Rejection was of the combined payload. Do not assign
				// evidence to its members and do not reassemble it on retry.
				status, sent = "pending", nil
				delay := retryAfter(attempt)
				if result.class == deliveryConfig {
					delay = refusalBackoff(attempt)
				}
				next = at + delay.Milliseconds()
				batch, isDigest, forceSingle = sql.NullString{}, false, true
				baseline = sql.NullInt64{}
			} else if result != nil && result.class == deliveryConfig {
				baseline = sql.NullInt64{Int64: successes, Valid: true}
			} else if accepted {
				// A successful retry of this payload cannot confirm itself.
				baseline, refusals = sql.NullInt64{}, 0
			}
			var remaining, delivered, revision any = r.remaining, r.delivered, r.smtpRevision
			if r.smtpRevision.Valid && r.smtpRevision.Int64 != r.configRevision {
				remaining, delivered, revision = nil, nil, nil
			}
			if result != nil && len(result.remaining) > 0 {
				raw, err := json.Marshal(result.remaining)
				if err != nil {
					return err
				}
				remaining, revision = string(raw), r.configRevision
			}
			var plainReceipts any
			if r.payload.Kind == "firing" && !r.combined {
				var accepted []int
				if result != nil {
					accepted = result.accepted
				} else if r.remaining.Valid && r.smtpRevision.Valid && r.smtpRevision.Int64 == r.configRevision {
					if err := json.Unmarshal([]byte(r.remaining.String), &accepted); err != nil {
						return err
					}
				}
				if len(accepted) > 0 {
					if previous, ok := delivered.(sql.NullString); ok && previous.Valid {
						var older []int
						if err := json.Unmarshal([]byte(previous.String), &older); err != nil {
							return err
						}
						accepted = append(append([]int(nil), accepted...), older...)
					}
					accepted = slices.Clone(accepted)
					slices.Sort(accepted)
					accepted = slices.Compact(accepted)
					raw, err := json.Marshal(accepted)
					if err != nil {
						return err
					}
					delivered, revision = string(raw), r.configRevision
					plainReceipts = delivered
				}
			}
			res, err := tx.ExecContext(ctx, `UPDATE alert_deliveries SET status=?,attempts=?,next_attempt_at=?,sent_at=?,last_error=?,lease_until=NULL,lease_id=NULL,smtp_remaining=?,smtp_delivered=?,smtp_revision=?,refusal_success_count=?,refusal_rounds=?,batch_id=?,is_digest=?,force_single=? WHERE id=? AND status='pending' AND lease_id=?`, status, attempt, next, sent, reason, remaining, delivered, revision, baseline, refusals, batch, isDigest, forceSingle, r.key, j.lease)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			fenced = fenced || n > 0
			if n > 0 && result != nil && result.class == deliveryConfig && !split && !channelWasDegraded {
				candidate = r.key
			}
			if n > 0 && plainReceipts != nil {
				if _, err := tx.ExecContext(ctx, `UPDATE alert_deliveries SET smtp_remaining=?,smtp_revision=? WHERE event_id=? AND channel_id=? AND kind='resolved' AND status='pending' AND lease_id IS NULL`, plainReceipts, r.configRevision, r.eventID, j.channel); err != nil {
					return err
				}
			}
			if n > 0 && r.combined && accepted {
				if _, err := tx.ExecContext(ctx, `UPDATE alert_deliveries SET status='failed',next_attempt_at=NULL,last_error='恢复已包含在延迟送达的告警中' WHERE event_id=? AND channel_id=? AND kind='resolved' AND status='pending' AND smtp_remaining IS NULL`, r.eventID, j.channel); err != nil {
					return err
				}
			}

		}
		if fenced {
			if accepted {
				if err := confirmRefusal(ctx, tx, j, at, successes); err != nil {
					return err
				}
			} else if result != nil && (result.class == deliveryConfig || channelWasDegraded && (result.class == deliveryRetry || result.class == deliveryRate || result.class == deliveryMessage)) {
				// A different failed probe supersedes any earlier candidate,
				// even when an outage presents a different failure class.
				if _, err := tx.ExecContext(ctx, `UPDATE alert_channels SET last_refused_delivery=? WHERE id=? AND updated_at=?`, candidate, j.channel, j.updated); err != nil {
					return err
				}
			}
			return m.saveChannelResult(ctx, tx, j.channel, j.updated, result, now, false)
		}
		return nil
	})
}
func (m *Module) deliver(ctx context.Context, j job) *deliveryError {
	c, err := m.getChannel(ctx, m.DB, j.channel)
	if err != nil {
		if ctx.Err() != nil {
			return failure(deliveryCanceled, "发送因停机取消")
		}
		return failure(deliveryRetry, "无法读取通知渠道，请检查渠道及面板主密钥")
	}
	if c.UpdatedAt != j.updated {
		return failure(deliveryCanceled, "通知渠道刚被更新")
	}
	if !c.Enabled {
		return failure(deliveryBlocked, "通知渠道已停用")
	}
	r := j.rows[0]
	if r.payload.Kind == "resolved" && r.remaining.Valid && r.smtpRevision.Valid && r.smtpRevision.Int64 != c.ConfigRevision {
		return failure(deliveryBlocked, "渠道收件人配置已变更，旧收件人的恢复通知无法发送")
	}
	return m.sender.send(ctx, c, j.payload)
}
func (m *Module) sendLoop(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		j, err := m.claim(ctx)
		if err != nil && ctx.Err() == nil {
			m.warn("无法领取告警发送任务", "")
		}
		if err != nil || j.key == "" {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			continue
		}
		result := m.deliver(ctx, j)
		write, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		err = m.finish(write, j, time.Now(), result)
		cancel()
		if err != nil {
			m.warn("无法保存告警发送结果", "")
		}
	}
}

func (m *Module) warn(message, typ string) {
	if m.Log != nil {
		m.Log.Warn(message, "rule_type", typ)
	}
}
func (m *Module) wakeRules() {
	select {
	case m.ruleWake <- struct{}{}:
	default:
	}
}
func (m *Module) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	m.stateMu.Lock()
	m.started = time.Now()
	m.stateMu.Unlock()
	var ch <-chan events.Event
	if m.subscription != nil {
		ch = m.subscription.C
		defer m.subscription.Close()
	}
	var workers sync.WaitGroup
	for range 4 {
		workers.Go(func() { m.sendLoop(ctx) })
	}
	workers.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case e := <-ch:
				switch e.Topic {
				case events.InstanceChanged, events.TunnelChanged, events.TrafficUpdated, events.NodeEvent, events.UpgradeChanged, events.BackupChanged, events.RevisionChanged:
				case events.LoginFailed, events.NodeChanged:
					if err := m.recordSignal(ctx, e, time.Now()); err != nil {
						m.warn("无法保存告警信号", "")
					}
				default:
					continue
				}
				m.wakeRules()
			}
		}
	})
	defer func() { cancel(); workers.Wait() }()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var dropped int64
	var lastEvaluation, lastMaintenance, lastRetention time.Time
	dirty := true
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-m.ruleWake:
			dirty = true
		case now := <-tick.C:
			if m.subscription != nil && m.subscription.Dropped() != dropped {
				dropped = m.subscription.Dropped()
				m.warn("部分进程内告警信号未送达；持续状态将重新读取", "")
			}
			if now.Sub(lastMaintenance) >= time.Second*5 {
				if err := m.maintain(ctx, time.Now()); err != nil {
					m.warn("无法维护告警队列和登录计数", "")
				}
				lastMaintenance = now
			}
			if now.Sub(lastRetention) >= time.Hour {
				if err := m.prune(ctx, now); err != nil {
					m.warn("告警历史保留策略未执行", "")
				}
				lastRetention = now
			}
			if dirty || now.Sub(lastEvaluation) >= reconcileInterval {
				if err := m.reconcile(ctx, now); err != nil && ctx.Err() == nil {
					m.warn("无法更新告警状态", "")
				}
				dirty = false
				lastEvaluation = now
			}
		}
	}
}
