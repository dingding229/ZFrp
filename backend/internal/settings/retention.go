package settings

import (
	"context"
	"database/sql"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/store"
)

// 由 auth 执行自己的 SQL；settings 只提供已配置的保留边界。
type auditPruner interface {
	PruneAuditBefore(context.Context, store.Querier, time.Time) (int64, error)
}

func (m *Module) pruneAudit(ctx context.Context, p auditPruner, now time.Time) error {
	for range 10 { // 每次运行有固定批次数量，批间释放 SQLite 写锁。
		var removed int64
		err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
			s, err := m.load(ctx, tx)
			if err != nil {
				return err
			}
			removed, err = p.PruneAuditBefore(ctx, tx, now.UTC().AddDate(0, 0, -s.AuditRetentionDays))
			return err
		})
		if err != nil || removed == 0 {
			return err
		}
	}
	return nil
}

func (m *Module) Run(ctx context.Context) error {
	p, ok := m.Audit.(auditPruner)
	if !ok {
		return nil
	}
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		if err := m.pruneAudit(ctx, p, time.Now()); err != nil && ctx.Err() == nil && m.Log != nil {
			m.Log.Warn("清理过期审计记录失败", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
