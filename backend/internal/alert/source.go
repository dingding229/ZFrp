package alert

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

var errSourceMissing = errors.New("未接入告警数据源")
var errOrphanSource = errors.New("未接入未记录实例清单")

type sourceHealth struct {
	status  string
	message *string
}

func (m *Module) inspectSource(ctx context.Context, r *rule, now time.Time) []snapshot {
	// No outbound provider operations here: only local producer readers.
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	groups, err := m.snapshot(ctx, *r, now)
	h := sourceHealth{status: "ok"}
	if err != nil {
		h.status = "unavailable"
		if len(groups) > 0 {
			h.status = "partial"
		}
		reason := "告警数据源读取失败，请检查面板状态"
		switch {
		case errors.Is(err, errOrphanSource) && len(groups) > 0:
			reason = "未接入未记录实例清单，已记录实例仍受监控"
		case errors.Is(err, errSourceMissing) || errors.Is(err, errOrphanSource) || apierr.From(err).Status == 501:
			reason = "告警数据源尚未接入或实现"
		}
		h.message = &reason
	}
	m.stateMu.Lock()
	old, found := m.sources[r.ID]
	m.sources[r.ID] = h
	m.stateMu.Unlock()
	if m.Log != nil && (!found && h.status != "ok" || found && (old.status != h.status || sourceText(old) != sourceText(h))) {
		m.Log.Warn("告警数据源状态变化", "rule_id", r.ID, "rule_type", r.Type, "source_status", h.status, "source_message", sourceText(h))
	}
	r.SourceStatus, r.SourceMessage = h.status, h.message
	return groups
}
func sourceText(h sourceHealth) string {
	if h.message == nil {
		return ""
	}
	return *h.message
}
func (m *Module) sourceView(ctx context.Context, r *rule) {
	m.stateMu.Lock()
	h, ok := m.sources[r.ID]
	m.stateMu.Unlock()
	if !ok || !r.Enabled {
		m.inspectSource(ctx, r, time.Now())
		return
	}
	r.SourceStatus, r.SourceMessage = h.status, h.message
}

// outcomeKey identifies the latest result already visible when a rule was
// enabled. Upgrade readers need no synthetic ordering field.
type outcomeKey struct {
	ID         string `json:"id"`
	FinishedAt int64  `json:"finished_at"`
}

func keyForOutcome(o Outcome) outcomeKey { return outcomeKey{o.ID, store.Millis(o.FinishedAt)} }

func (m *Module) outcomeBaseline(ctx context.Context, typ string) (sql.NullInt64, map[string]outcomeKey) {
	var source func(context.Context) ([]Outcome, error)
	switch typ {
	case backupFailed:
		source = m.Backups
	case upgradeFailed:
		source = m.Upgrades
	}
	if source == nil {
		return sql.NullInt64{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	rows, err := source(ctx)
	if err != nil {
		return sql.NullInt64{}, nil
	}
	latest := make(map[string]Outcome)
	var limit int64
	sequenced := typ == backupFailed
	for _, o := range rows {
		key := "panel"
		if typ == upgradeFailed {
			if o.InstanceID == "" || o.Status == "partial" {
				return sql.NullInt64{}, nil
			}
			key = o.InstanceID
		}
		if !terminalOutcome(o.Status) {
			continue
		}
		if o.ID == "" || o.FinishedAt.IsZero() {
			return sql.NullInt64{}, nil
		}
		if o.Sequence <= 0 {
			sequenced = false
		}
		limit = max(limit, o.Sequence)
		if prev, ok := latest[key]; !ok || laterOutcome(o, prev) {
			latest[key] = o
		}
	}
	baseline := make(map[string]outcomeKey, len(latest))
	for key, o := range latest {
		baseline[key] = keyForOutcome(o)
	}
	// S4b already exposes a durable sequence for real ordering after wall-clock
	// rollback. O4 already selects one terminal result per instance, and needs
	// only the operation ID plus end time to identify that result.
	return sql.NullInt64{Int64: limit, Valid: sequenced}, baseline
}

func terminalOutcome(status string) bool {
	switch status {
	case "failed", "succeeded", "rolled_back", "applied", "synced":
		return true
	}
	return false
}
