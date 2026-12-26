package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/id"
	"github.com/dingding229/ZFrp/backend/internal/logging"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

// Record 加入调用方事务。Detail 只传结构化元数据，不传原始请求或错误。
func (m *Module) Record(ctx context.Context, q store.Querier, e AuditEntry) error {
	if q == nil {
		q = m.DB
	}
	detail := map[string]any{}
	if e.Detail != nil {
		// 规范化结构体、具名类型和列表，确保嵌套字段也经过脱敏。
		raw, err := json.Marshal(e.Detail)
		if err != nil || len(raw) > 64*1024 {
			return errors.New("审计详情无效或过大")
		}
		decoder := json.NewDecoder(strings.NewReader(string(raw)))
		decoder.UseNumber()
		if err := decoder.Decode(&detail); err != nil {
			return errors.New("审计详情无效")
		}
		redactDetail(detail)
	}
	encoded, err := json.Marshal(detail)
	if err != nil {
		return errors.New("无法编码审计详情")
	}
	result := "success"
	if e.Failed {
		result = "failure"
	}
	_, err = q.ExecContext(ctx, `INSERT INTO audit_logs
		(id, actor, action, target_type, target_id, ip, request_id, result, detail, created_at, source_key)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id.New(id.Audit), e.Actor, e.Action,
		e.TargetType, e.TargetID, httpapi.ClientIP(ctx), httpapi.RequestID(ctx), result, string(encoded), store.Millis(time.Now()), sourceKey(httpapi.ClientIP(ctx)))
	return err
}

func redactDetail(value any) {
	switch v := value.(type) {
	case map[string]any:
		for key, item := range v {
			normalized := strings.NewReplacer("_", "", "-", "", " ", "", ".", "").Replace(strings.ToLower(key))
			if logging.IsSensitive(key) || strings.Contains(normalized, "apikey") || strings.Contains(normalized, "privatekey") ||
				strings.Contains(normalized, "password") || strings.Contains(normalized, "passwd") ||
				strings.Contains(normalized, "recovery") || strings.Contains(normalized, "passphrase") ||
				strings.Contains(normalized, "enrollcode") || strings.Contains(normalized, "setupcode") ||
				strings.HasSuffix(normalized, "key") || strings.HasSuffix(normalized, "url") ||
				strings.HasSuffix(normalized, "header") || strings.HasSuffix(normalized, "headers") ||
				normalized == "code" || normalized == "otp" {
				v[key] = logging.Redacted
			} else {
				redactDetail(item)
			}
		}
	case []any:
		for _, item := range v {
			redactDetail(item)
		}
	}
}

const (
	perSourceFailureAuditLimit = 3
	globalFailureAuditLimit    = 120
)

// recordAuthFailure 只限量失败记录；不影响真正的限速、失败事件或成功审计。
// 返回是否省略，调用方应在事务提交后更新汇总。
func (m *Module) recordAuthFailure(ctx context.Context, q store.Querier, action string) (bool, error) {
	var recent int
	now := time.Now()
	start, end := store.Millis(now.Add(-time.Minute)), store.Millis(now)
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM audit_logs
		WHERE action LIKE 'auth.%' AND action <> 'auth.failure_summary' AND result = 'failure' AND source_key = ? AND created_at > ? AND created_at <= ? LIMIT ?)`,
		sourceKey(httpapi.ClientIP(ctx)), start, end, perSourceFailureAuditLimit).Scan(&recent); err != nil {
		return false, err
	}
	if recent >= perSourceFailureAuditLimit {
		return true, nil
	}
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM audit_logs
		WHERE action LIKE 'auth.%' AND action <> 'auth.failure_summary' AND result = 'failure' AND created_at > ? AND created_at <= ? LIMIT ?)`,
		start, end, globalFailureAuditLimit).Scan(&recent); err != nil {
		return false, err
	}
	if recent >= globalFailureAuditLimit {
		return true, nil
	}
	return false, m.Record(ctx, q, AuditEntry{Actor: "admin", Action: action, Failed: true})
}

// PruneAuditBefore 删除一个小批次，以便保留策略可以释放写锁后再继续。
func (m *Module) PruneAuditBefore(ctx context.Context, q store.Querier, cutoff time.Time) (int64, error) {
	result, err := q.ExecContext(ctx, `DELETE FROM audit_logs WHERE id IN (
		SELECT id FROM audit_logs WHERE created_at < ? ORDER BY created_at, id LIMIT 1000)`, store.Millis(cutoff))
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// 记录已经完成但被拒绝的验证；绝不带凭证内容。
func (m *Module) auditedRejection(ctx context.Context, attempt *attemptReservation, action string, rejected error) error {
	attempt.kept = true
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	var omitted bool
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if err := attempt.retain(ctx, tx); err != nil {
			return err
		}
		var err error
		omitted, err = m.recordAuthFailure(ctx, tx, action)
		return err
	})
	if err != nil {
		return err
	}
	attempt.settled = true
	if omitted {
		m.throttle.note(sourceKey(httpapi.ClientIP(ctx)), false)
	}
	return rejected
}
