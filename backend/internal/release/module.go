// Package release 缓存 frp 官方版本与校验值，并编排面板侧版本切换。
package release

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/settings"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

// UpgradeEnqueuer 将版本切换登记到传入的事务中，返回该持久命令的 ID。
// 实现者负责分配 seq/revision，由 Gateway 按协议的升级屏障发送和重发。
type UpgradeEnqueuer interface {
	Upgrade(ctx context.Context, q store.Querier, jobID, instanceID, version string) (commandID string, err error)
}

type Deps struct {
	Log       *slog.Logger
	DB        *store.DB
	Bus       *events.Bus
	Audit     auth.Auditor
	Settings  settings.Service
	Instances instance.Service // 保留现有组装依赖；第二部分接入实际下发
	Gateway   node.Gateway
	Upgrades  UpgradeEnqueuer // 第一部分只注入测试实现
}

type Module struct {
	Deps
	upstream  *http.Client
	refreshMu sync.Mutex
	wake      chan struct{}
}

var _ instance.AssetResolver = (*Module)(nil)

func New(d Deps) *Module {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	m := &Module{Deps: d, upstream: upstreamClient(), wake: make(chan struct{}, 1)}
	if d.Gateway != nil {
		d.Gateway.Handle(protocol.TypeProgress, m.onProgress)
		// O1 可能在回调之后才提交结果。仅唤醒；定时对账以已落库的结果为准。
		d.Gateway.Handle(protocol.TypeResult, func(context.Context, string, protocol.Envelope) error {
			m.signal()
			return nil
		})
	}
	return m
}

func (m *Module) signal() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Module) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	wg.Go(func() { m.refreshLoop(ctx) })
	defer wg.Wait()
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := m.advance(ctx); err != nil && ctx.Err() == nil {
			m.Log.Warn("版本切换任务对账失败")
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		case <-m.wake:
		}
	}
	return nil
}

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /frp-releases", httpapi.Admin, m.listReleases)
	r.Handle("POST /frp-releases/refresh", httpapi.Admin, m.refreshReleases)
	r.Handle("GET /upgrades", httpapi.Admin, m.listUpgrades)
	r.Handle("POST /upgrades", httpapi.Admin, m.createUpgrade)
	r.Handle("GET /upgrades/{id}", httpapi.Admin, m.getUpgrade)
}
