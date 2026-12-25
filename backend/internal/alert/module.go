// Package alert 根据事件判断告警并发送通知。数据表：alert_channels、alert_rules、alert_rule_channels、alert_events、alert_deliveries。
package alert

import (
	"context"
	"log/slog"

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

// OrphanRef identifies an unrecorded process on a specific node. The source
// includes processes awaiting removal acknowledgement.
type OrphanRef struct{ NodeID, InstanceID string }

// Outcome is a durable snapshot of a backup or upgrade, not its provider error.
// Status is failed, succeeded, rolled_back (upgrade only), or a nonterminal status.
type Outcome struct{ ID, Status string }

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

	// Adapters must read authoritative module state, including across restarts.
	// Nil adapters are explicitly reported when the runner starts.
	Orphans  func(context.Context) ([]OrphanRef, error)
	Backups  func(context.Context) ([]Outcome, error)
	Upgrades func(context.Context) ([]Outcome, error)
}

type Module struct {
	Deps
	sender   deliverySender
	ruleWake chan struct{}
}

var _ Service = (*Module)(nil)

func New(d Deps) *Module {
	return &Module{Deps: d, sender: newSender(), ruleWake: make(chan struct{}, 1)}
}

func (m *Module) FiringCount(ctx context.Context) (int, error) {
	var n int
	err := m.DB.QueryRowContext(ctx, `SELECT count(*) FROM alert_events WHERE status='firing'`).Scan(&n)
	return n, err
}

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /alert-channels", httpapi.Admin, m.listChannels)
	r.Handle("POST /alert-channels", httpapi.Admin, m.createChannel)
	r.Handle("PATCH /alert-channels/{id}", httpapi.Admin, m.updateChannel)
	r.Handle("DELETE /alert-channels/{id}", httpapi.Admin, m.deleteChannel)
	r.Handle("POST /alert-channels/{id}/test", httpapi.Admin, m.testChannel)
	r.Handle("GET /alert-rules", httpapi.Admin, m.listRules)
	r.Handle("POST /alert-rules", httpapi.Admin, m.createRule)
	r.Handle("PATCH /alert-rules/{id}", httpapi.Admin, m.updateRule)
	r.Handle("DELETE /alert-rules/{id}", httpapi.Admin, m.deleteRule)
	r.Handle("GET /alert-events", httpapi.Admin, m.listEvents)
}
