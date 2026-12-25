// Package settings 管理可在界面修改的全局设置。数据表：settings。
package settings

import (
	"context"
	"log/slog"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

// Settings 与 openapi 中的 Settings 对应。
type Settings struct {
	PublicURL          string `json:"public_url"`
	Timezone           string `json:"timezone"`
	FRPDownloadMirror  string `json:"frp_download_mirror"` // 为空则直连官方 Release
	EventRetentionDays int    `json:"event_retention_days"`
	AuditRetentionDays int    `json:"audit_retention_days"`
	HourlyStatsDays    int    `json:"hourly_stats_days"`
	DailyStatsDays     int    `json:"daily_stats_days"`
}

type Service interface {
	Get(ctx context.Context) (Settings, error)
}

type Deps struct {
	Log   *slog.Logger
	DB    *store.DB
	Audit auth.Auditor
}

type Module struct{ Deps }

var _ Service = (*Module)(nil)

func New(d Deps) *Module { return &Module{d} }

func (m *Module) Get(context.Context) (Settings, error) {
	return Settings{}, apierr.NotImplemented("settings.get")
}

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /settings", httpapi.Admin, httpapi.Todo("settings.get"))
	r.Handle("PATCH /settings", httpapi.Admin, httpapi.Todo("settings.update"))
}
