package auth

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

type auditView struct {
	ID         string          `json:"id"`
	Actor      string          `json:"actor"`
	Action     string          `json:"action"`
	TargetType string          `json:"target_type"`
	TargetID   string          `json:"target_id"`
	IP         string          `json:"ip"`
	Result     string          `json:"result"`
	Detail     json.RawMessage `json:"detail"`
	CreatedAt  time.Time       `json:"created_at"`
}

func ceilMillis(t time.Time) int64 {
	ms := store.Millis(t)
	if t.Nanosecond()%int(time.Millisecond) != 0 {
		ms++
	}
	return ms
}

func (m *Module) listAuditLogs(w http.ResponseWriter, r *http.Request) error {
	page, err := httpapi.ParsePage(r)
	if err != nil {
		return err
	}
	filters := r.URL.Query()
	to := time.Now()
	var from time.Time
	for field, dest := range map[string]*time.Time{"from": &from, "to": &to} {
		if raw := filters.Get(field); raw != "" {
			value, err := time.Parse(time.RFC3339Nano, raw)
			if err != nil || value.IsZero() {
				return fieldError(field, "时间须为 RFC3339 格式")
			}
			*dest = value
		}
	}
	if !from.IsZero() && !from.Before(to) {
		return fieldError("to", "结束时间须晚于起始时间")
	}
	where := []string{"created_at < ?"}
	args := []any{ceilMillis(to)}
	if !from.IsZero() {
		where = append(where, "created_at >= ?")
		args = append(args, ceilMillis(from))
	}
	for _, field := range []string{"action", "target_id", "result"} {
		if value := filters.Get(field); value != "" {
			if field == "result" && value != "success" && value != "failure" {
				return fieldError(field, "结果须为 success 或 failure")
			}
			where = append(where, field+" = ?")
			args = append(args, value)
		}
	}
	condition := ` FROM audit_logs WHERE ` + strings.Join(where, " AND ")
	out := httpapi.Page[auditView]{Items: make([]auditView, 0), Page: page.Page, PageSize: page.Size}
	ctx := r.Context()
	// 同一快照读取总数和当前页；所有过滤值通过 SQL 参数传递。
	tx, err := m.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	err = func() error {
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*)`+condition, args...).Scan(&out.Total); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT id, actor, action, target_type, target_id, ip, result, detail, created_at`+condition+
			` ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`, append(args, page.Size, page.Offset())...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var item auditView
			var detail string
			var ms int64
			if err := rows.Scan(&item.ID, &item.Actor, &item.Action, &item.TargetType, &item.TargetID, &item.IP, &item.Result, &detail, &ms); err != nil {
				return err
			}
			item.CreatedAt = store.FromMillis(ms)
			// 再次脱敏，兼容早期审计以及从旧备份恢复的记录。
			var normalized map[string]any
			decoder := json.NewDecoder(strings.NewReader(detail))
			decoder.UseNumber()
			if err := decoder.Decode(&normalized); err != nil || normalized == nil {
				normalized = map[string]any{}
			}
			redactDetail(normalized)
			item.Detail, err = json.Marshal(normalized)
			if err != nil {
				return err
			}
			out.Items = append(out.Items, item)
		}
		return rows.Err()
	}()
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, out)
}
