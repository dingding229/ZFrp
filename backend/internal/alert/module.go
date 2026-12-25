// Package alert 根据事件判断告警并发送通知。数据表：alert_channels、alert_rules、alert_rule_channels、alert_events、alert_deliveries。
package alert

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/settings"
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

// DeploymentRef adapts O2's LatestDeployments result. State is pending,
// succeeded or failed and At is when that state was recorded.
type DeploymentRef struct {
	InstanceID, Name, State string
	At                      time.Time
}

// Outcome is a durable snapshot of a backup or upgrade, not its provider error.
// Status is failed, succeeded, rolled_back (upgrade only), or a nonterminal status.
type Outcome struct {
	// ID is the operation ID, InstanceID the affected instance (upgrade only).
	ID, InstanceID, Name, Status string
	// Sequence optionally supplies the producer’s durable ordering, independent of wall-time rollback.
	Sequence   int64
	FinishedAt time.Time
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
	Settings  settings.Service

	// Adapters must read authoritative module state, including across restarts.
	// Unavailable adapters are reported when a rule probes its source.
	Orphans     func(context.Context) ([]OrphanRef, error)
	Backups     func(context.Context) ([]Outcome, error)
	Upgrades    func(context.Context) ([]Outcome, error)
	Deployments func(context.Context) ([]DeploymentRef, error)
}

type Module struct {
	Deps
	sender       deliverySender
	ruleWake     chan struct{}
	subscription *events.Subscription
	stateMu      sync.Mutex
	started      time.Time
	seenOnline   map[string]bool
	sources      map[string]sourceHealth
}

var _ Service = (*Module)(nil)

func New(d Deps) *Module {
	m := &Module{Deps: d, sender: newSender(), ruleWake: make(chan struct{}, 1), seenOnline: map[string]bool{}, sources: map[string]sourceHealth{}}
	if d.Bus != nil {
		m.subscription = d.Bus.Subscribe(1024)
	}
	return m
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
