package alert

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

type eventDelivery struct {
	ChannelName string `json:"channel_name"`
	Kind        string `json:"kind"`
	Status      string `json:"status"`
	LastError   string `json:"last_error"`
}
type alertEvent struct {
	ID         string          `json:"id"`
	RuleID     *string         `json:"rule_id"`
	RuleType   string          `json:"rule_type"`
	TargetType string          `json:"target_type"`
	TargetID   string          `json:"target_id"`
	TargetName string          `json:"target_name"`
	Status     string          `json:"status"`
	Message    string          `json:"message"`
	FiredAt    time.Time       `json:"fired_at"`
	ResolvedAt *time.Time      `json:"resolved_at"`
	Deliveries []eventDelivery `json:"deliveries"`
}

func (m *Module) listEvents(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	page, err := httpapi.ParsePage(r)
	if err != nil {
		return err
	}
	out := httpapi.Page[alertEvent]{Items: []alertEvent{}, Page: page.Page, PageSize: page.Size}
	filters, args := []string{}, []any{}
	from, to := time.Time{}, time.Now()
	q := r.URL.Query()
	for _, f := range []struct {
		param string
		t     *time.Time
	}{{"from", &from}, {"to", &to}} {
		if raw := q.Get(f.param); raw != "" {
			v, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				return invalid(f.param, "时间必须为 RFC 3339 格式")
			}
			*f.t = v
		}
	}
	if !from.IsZero() {
		if !from.Before(to) {
			return invalid("from", "起始时间必须早于结束时间")
		}
		filters = append(filters, "fired_at>=?")
		args = append(args, ceilMillis(from))
	}
	filters = append(filters, "fired_at<?")
	args = append(args, ceilMillis(to))
	if stat := q.Get("status"); stat != "" {
		if stat != "firing" && stat != "resolved" {
			return invalid("status", "未知告警状态")
		}
		filters = append(filters, "status=?")
		args = append(args, stat)
	}
	where := " WHERE " + strings.Join(filters, " AND ")
	// Read transactions use a reserved writer lock in store.DB. Keep this page
	// snapshot short: retrieve only indexed page rows and their delivery summaries.
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM alert_events`+where, args...).Scan(&out.Total); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT id,rule_id,rule_type,target_type,target_id,target_name,status,message,fired_at,resolved_at FROM alert_events`+where+` ORDER BY fired_at DESC,id DESC LIMIT ? OFFSET ?`, append(args, page.Size, page.Offset())...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			e := alertEvent{Deliveries: []eventDelivery{}}
			var fired int64
			var resolved sql.NullInt64
			if err := rows.Scan(&e.ID, &e.RuleID, &e.RuleType, &e.TargetType, &e.TargetID, &e.TargetName, &e.Status, &e.Message, &fired, &resolved); err != nil {
				return err
			}
			e.FiredAt = store.FromMillis(fired)
			if resolved.Valid {
				day := store.FromMillis(resolved.Int64)
				e.ResolvedAt = &day
			}
			out.Items = append(out.Items, e)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
		for i := range out.Items {
			e := &out.Items[i]
			if err := loadDeliveries(ctx, tx, e); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, 200, out)
}
func ceilMillis(t time.Time) int64 {
	ms := store.Millis(t)
	if t.Nanosecond()%1_000_000 != 0 {
		ms++
	}
	return ms
}

func loadDeliveries(ctx context.Context, q store.Querier, e *alertEvent) error {
	rows, err := q.QueryContext(ctx, `SELECT channel_name,kind,status,last_error FROM alert_deliveries WHERE event_id=? ORDER BY created_at,kind,id`, e.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var d eventDelivery
		if err := rows.Scan(&d.ChannelName, &d.Kind, &d.Status, &d.LastError); err != nil {
			return err
		}
		e.Deliveries = append(e.Deliveries, d)
	}
	return rows.Err()
}
