package node

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/id"
	"github.com/dingding229/ZFrp/backend/internal/logging"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

// Event 是一条节点或实例事件，对应 openapi 的 NodeEvent。
type Event struct {
	ID         string              `json:"id"`
	NodeID     string              `json:"node_id"`
	NodeName   string              `json:"node_name"`
	InstanceID *string             `json:"instance_id"`
	Level      protocol.EventLevel `json:"level"`
	Type       string              `json:"type"`
	Message    string              `json:"message"`
	OccurredAt time.Time           `json:"occurred_at"`
}

const maxRecentEvents = 100

// RecentEvents 返回最近的事件，新的在前，供总览使用。limit 限制在 1 至 100。
func (m *Module) RecentEvents(ctx context.Context, limit int) ([]Event, error) {
	return m.queryEvents(ctx, `ORDER BY e.occurred_at DESC, e.rowid DESC LIMIT ?`, min(max(limit, 1), maxRecentEvents))
}

func (m *Module) queryEvents(ctx context.Context, rest string, args ...any) ([]Event, error) {
	rows, err := m.DB.QueryContext(ctx, `SELECT e.id, e.node_id, n.name, e.instance_id, e.level, e.type, e.message, e.occurred_at
		FROM node_events e JOIN nodes n ON n.id = e.node_id `+rest, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var e Event
		var at int64
		if err := rows.Scan(&e.ID, &e.NodeID, &e.NodeName, &e.InstanceID, &e.Level, &e.Type, &e.Message, &at); err != nil {
			return nil, err
		}
		e.OccurredAt = store.FromMillis(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (m *Module) handleListEvents(w http.ResponseWriter, r *http.Request) error {
	page, err := httpapi.ParsePage(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	where, args := `WHERE 1 = 1`, []any{}
	for _, f := range []struct{ name, op string }{{"from", ">="}, {"to", "<"}} {
		raw := q.Get(f.name)
		if raw == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return apierr.Validation(apierr.FieldError{Field: f.name, Code: "invalid", Message: "必须是 RFC 3339 时间"})
		}
		where, args = where+` AND e.occurred_at `+f.op+` ?`, append(args, store.Millis(t))
	}
	if level := q.Get("level"); level != "" {
		if !validLevel(protocol.EventLevel(level)) {
			return apierr.Validation(apierr.FieldError{Field: "level", Code: "invalid", Message: "必须是 info、warning 或 error"})
		}
		where, args = where+` AND e.level = ?`, append(args, level)
	}
	for _, name := range []string{"node_id", "instance_id"} {
		if v := q.Get(name); v != "" {
			where, args = where+` AND e.`+name+` = ?`, append(args, v)
		}
	}
	var total int
	if err := m.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM node_events e `+where, args...).Scan(&total); err != nil {
		return err
	}
	items, err := m.queryEvents(r.Context(), where+` ORDER BY e.occurred_at DESC, e.rowid DESC LIMIT ? OFFSET ?`, append(args, page.Size, page.Offset())...)
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, httpapi.Page[Event]{Items: items, Page: page.Page, PageSize: page.Size, Total: total})
}

func validLevel(l protocol.EventLevel) bool {
	return l == protocol.LevelInfo || l == protocol.LevelWarning || l == protocol.LevelError
}

// RecordEvent 供其他模块记录由面板发现的节点或实例事件。每次调用都写入一条，去重由调用方负责。
// 在自己的连接上执行，不要在持有写事务时调用。
func (m *Module) RecordEvent(ctx context.Context, nodeID string, e protocol.Event) error {
	if !validLevel(e.Level) || e.Type == "" {
		return fmt.Errorf("事件无效：level=%q type=%q", e.Level, e.Type)
	}
	return m.saveEvent(ctx, nodeID, "", id.New(id.Event), e)
}

// recordEvent 记录面板自己产生的节点事件。失败只写日志，不影响主流程。
func (m *Module) recordEvent(ctx context.Context, nodeID string, level protocol.EventLevel, typ, message string) {
	if err := m.RecordEvent(ctx, nodeID, protocol.Event{Level: level, Type: typ, Message: message}); err != nil && ctx.Err() == nil {
		m.Log.Error("记录事件失败", "node_id", nodeID, "type", typ, "error", err)
	}
}

// saveEvent 写入事件并通知订阅者；相同 ID 只写入、通知一次。来自 agent 的事件须给出 credentialID，在同一事务中核对它仍有效。
func (m *Module) saveEvent(ctx context.Context, nodeID, credentialID, eventID string, e protocol.Event) error {
	detail := map[string]string{}
	for k, v := range e.Detail {
		if logging.IsSensitive(k) {
			v = logging.Redacted
		}
		detail[clip(k, 64)] = clip(v, 2000)
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	now := time.Now()
	if e.OccurredAt.IsZero() || e.OccurredAt.After(now) { // 设备时钟可能不准
		e.OccurredAt = now
	}
	var instanceID *string
	if e.InstanceID != "" {
		v := clip(e.InstanceID, 64)
		instanceID = &v
	}
	var added int64
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if credentialID != "" {
			if ok, err := credentialActive(ctx, tx, credentialID); err != nil {
				return err
			} else if !ok {
				return errNotCurrent
			}
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO node_events (id, node_id, instance_id, level, type, message, detail, occurred_at, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (id) DO NOTHING`,
			eventID, nodeID, instanceID, e.Level, clip(e.Type, 64), clip(e.Message, 2000), string(raw), store.Millis(e.OccurredAt), store.Millis(now))
		if err != nil {
			return err
		}
		added, err = res.RowsAffected()
		return err
	})
	if err != nil || added == 0 {
		return err
	}
	if list, err := m.queryEvents(ctx, `WHERE e.id = ?`, eventID); err == nil && len(list) == 1 {
		m.Bus.Publish(events.NodeEvent, nodeID, list[0])
	}
	return nil
}
