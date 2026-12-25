// Package alert 根据事件判断告警并发送通知。数据表：alert_channels、alert_rules、alert_rule_channels、alert_events、alert_deliveries。
package alert

import (
	"context"
	"log/slog"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/stats"
	"github.com/dingding229/ZFrp/backend/internal/store"
	"github.com/dingding229/ZFrp/backend/internal/tunnel"
)

type Service interface {
	FiringCount(ctx context.Context) (int, error)
}

type Deps struct {
	Log       *slog.Logger
	DB        *store.DB
	Secrets   *secret.Box
	Bus       *events.Bus
	Audit     auth.Auditor
	Nodes     node.Service
	Instances instance.Service
	Tunnels   tunnel.Service
	Stats     stats.Service
}

type Module struct{ Deps }

var _ Service = (*Module)(nil)

func New(d Deps) *Module { return &Module{d} }

func (m *Module) FiringCount(context.Context) (int, error) {
	return 0, apierr.NotImplemented("alert.count")
}

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /alert-channels", httpapi.Admin, httpapi.Todo("alert.list_channels"))
	r.Handle("POST /alert-channels", httpapi.Admin, httpapi.Todo("alert.create_channel"))
	r.Handle("PATCH /alert-channels/{id}", httpapi.Admin, httpapi.Todo("alert.update_channel"))
	r.Handle("DELETE /alert-channels/{id}", httpapi.Admin, httpapi.Todo("alert.delete_channel"))
	r.Handle("POST /alert-channels/{id}/test", httpapi.Admin, httpapi.Todo("alert.test_channel"))
	r.Handle("GET /alert-rules", httpapi.Admin, httpapi.Todo("alert.list_rules"))
	r.Handle("POST /alert-rules", httpapi.Admin, httpapi.Todo("alert.create_rule"))
	r.Handle("PATCH /alert-rules/{id}", httpapi.Admin, httpapi.Todo("alert.update_rule"))
	r.Handle("DELETE /alert-rules/{id}", httpapi.Admin, httpapi.Todo("alert.delete_rule"))
	r.Handle("GET /alert-events", httpapi.Admin, httpapi.Todo("alert.list_events"))
}
