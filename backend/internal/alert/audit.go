package alert

import (
	"context"

	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

func (m *Module) audit(ctx context.Context, q store.Querier, operation, kind, key, typ string, enabled, failed bool, fields []string) error {
	if m.Audit == nil {
		return nil
	}
	// Do not include even the display name: someone could paste a URL or token into it.
	return m.Audit.Record(ctx, q, auth.AuditEntry{Actor: "admin", Action: kind + "." + operation, TargetType: kind, TargetID: key, Failed: failed, Detail: map[string]any{"type": typ, "enabled": enabled, "changed_fields": fields}})
}
