package auth

import (
	"context"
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
		(id, actor, action, target_type, target_id, ip, request_id, result, detail, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id.New(id.Audit), e.Actor, e.Action,
		e.TargetType, e.TargetID, httpapi.ClientIP(ctx), httpapi.RequestID(ctx), result, string(encoded), store.Millis(time.Now()))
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
				strings.Contains(normalized, "sessionkey") || normalized == "code" || normalized == "otp" || normalized == "key" {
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
