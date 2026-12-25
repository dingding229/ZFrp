package alert

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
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

// Producers supplying durable sequence numbers must order terminal results
// globally per source. A read that lacks that contract falls back to wall time.
func (m *Module) outcomeWatermark(ctx context.Context, typ string) sql.NullInt64 {
	var source func(context.Context) ([]Outcome, error)
	switch typ {
	case backupFailed:
		source = m.Backups
	case upgradeFailed:
		source = m.Upgrades
	}
	if source == nil {
		return sql.NullInt64{}
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	rows, err := source(ctx)
	if err != nil {
		return sql.NullInt64{}
	}
	var limit int64
	for _, o := range rows {
		if typ == upgradeFailed && (o.InstanceID == "" || o.Status == "partial") {
			return sql.NullInt64{}
		}
		if o.Status != "failed" && o.Status != "succeeded" && o.Status != "rolled_back" && o.Status != "applied" && o.Status != "synced" {
			continue
		}
		if o.Sequence <= 0 || typ == upgradeFailed && o.InstanceID == "" || o.FinishedAt.IsZero() {
			return sql.NullInt64{}
		}
		limit = max(limit, o.Sequence)
	}
	return sql.NullInt64{Int64: limit, Valid: true}
}
