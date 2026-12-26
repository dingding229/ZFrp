// Package app 组装并运行面板。它是唯一知道所有模块具体类型的地方。
package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/alert"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/backup"
	"github.com/dingding229/ZFrp/backend/internal/config"
	"github.com/dingding229/ZFrp/backend/internal/configimport"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/frpc"
	"github.com/dingding229/ZFrp/backend/internal/frps"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/logs"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/overview"
	"github.com/dingding229/ZFrp/backend/internal/realtime"
	"github.com/dingding229/ZFrp/backend/internal/release"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/settings"
	"github.com/dingding229/ZFrp/backend/internal/stats"
	"github.com/dingding229/ZFrp/backend/internal/store"
	"github.com/dingding229/ZFrp/backend/internal/tunnel"
	"github.com/dingding229/ZFrp/backend/internal/version"
)

// ErrRestart 表示应重新启动面板，例如恢复备份之后。
var ErrRestart = errors.New("请求重启")

const shutdownTimeout = 15 * time.Second

// Runner 是需要后台任务的模块可选实现的接口。ctx 取消后应尽快返回；提前返回错误会让面板退出。
type Runner interface {
	Run(ctx context.Context) error
}

// Run 运行面板直到 ctx 取消。
func Run(ctx context.Context, cfg config.Server, log *slog.Logger) (err error) {
	startedAt := time.Now()
	hooks, err := restoreHooks()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return fmt.Errorf("创建数据目录: %w", err)
	}
	unlock, err := lockDataDir(cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	if err := backup.ApplyPending(cfg.DataDir); err != nil {
		return err
	}
	box, err := loadSecrets(cfg)
	if err != nil {
		return err
	}
	db, err := store.Open(ctx, cfg.DatabasePath())
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	applied, err := migrate(ctx, log, db, func(ctx context.Context) error {
		_, err := backup.BeforeMigration(ctx, db, cfg.DataDir)
		return err
	})
	if err != nil {
		return err
	}
	schema, err := db.SchemaVersion(ctx)
	if err != nil {
		return err
	}
	log.Info("数据库已就绪", "migrations_applied", applied, "schema_version", schema)

	switch {
	case cfg.PublicURL == nil:
		log.Warn("未设置 ZFRP_PUBLIC_URL。直接访问面板时可忽略；面板在 HTTPS 反向代理后面时必须设置，否则登录 Cookie 不带 Secure")
	case len(cfg.TrustedProxies) == 0:
		log.Warn("已设置 ZFRP_PUBLIC_URL，但未配置 ZFRP_TRUSTED_PROXIES；若经反向代理访问，登录限速将把用户视为同一来源，请只信任面板看到的实际代理地址或专用网段")
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	adminAuth, agentAuth, modules, err := build(cfg, log, db, box, startedAt, hooks, func() { cancel(ErrRestart) })
	if err != nil {
		return err
	}
	handler, err := httpapi.New(httpapi.Options{
		Log: log, AdminAuth: adminAuth, AgentAuth: agentAuth, TrustedProxies: cfg.TrustedProxies, PublicURL: cfg.PublicURL,
		WebDir: cfg.WebDir, Ready: db.PingContext, Modules: modules,
	})
	if err != nil {
		return err
	}
	return serve(ctx, cancel, cfg.Listen, handler, modules, log)
}

// migrate 执行待执行的迁移。已有数据的数据库先调用 backup，失败则不迁移，面板退出并报告原因。
func migrate(ctx context.Context, log *slog.Logger, db *store.DB, backup func(context.Context) error) (int, error) {
	upgrade, err := db.NeedsUpgrade(ctx)
	if err != nil {
		return 0, err
	}
	switch {
	case !upgrade:
	case backup == nil:
		return 0, errors.New("数据库需要升级，但未配置迁移前备份")
	default:
		log.Info("数据库需要升级，先备份")
		if err := backup(ctx); err != nil {
			return 0, fmt.Errorf("迁移前备份失败，数据库未升级: %w", err)
		}
	}
	return db.Migrate(ctx)
}

func loadSecrets(cfg config.Server) (*secret.Box, error) {
	_, err := os.Stat(cfg.DatabasePath())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	key, err := secret.LoadOrCreateKey(cfg.KeyPath(), err != nil)
	if err != nil {
		return nil, err
	}
	return secret.NewBox(key)
}

// 实例的消息、命令、解除管理和事件必须使用同一个真实节点模块。
var (
	_ node.Gateway           = (*node.Module)(nil)
	_ instance.NodeRevoker   = (*node.Module)(nil)
	_ instance.EventRecorder = (*node.Module)(nil)
)

// build 按依赖顺序创建模块。依赖方向见 docs/architecture.md。
func build(cfg config.Server, log *slog.Logger, db *store.DB, box *secret.Box, startedAt time.Time, hooks backup.RestoreHooks, restart func()) (httpapi.AdminAuthenticator, httpapi.AgentAuthenticator, []httpapi.Module, error) {
	if err := validateRestoreHooks(hooks); err != nil {
		return nil, nil, nil, err
	}
	bus := events.NewBus()
	l := func(name string) *slog.Logger { return log.With("module", name) }

	au := auth.New(auth.Deps{Log: l("auth"), DB: db, Secrets: box, Bus: bus, SetupToken: cfg.SetupToken, PublicURL: cfg.PublicURL})
	se := settings.New(settings.Deps{Log: l("settings"), DB: db, Audit: au, PublicURL: cfg.PublicURL})
	no := node.New(node.Deps{Log: l("node"), DB: db, Secrets: box, Bus: bus, Audit: au, Settings: se, AgentBinDir: cfg.AgentBinDir})
	in := instance.New(instance.Deps{Log: l("instance"), DB: db, Secrets: box, Bus: bus, Audit: au, Nodes: no, Gateway: no})
	fs := frps.New(frps.Deps{Log: l("frps"), DB: db, Secrets: box, Audit: au, Nodes: no, Instances: in})
	fc := frpc.New(frpc.Deps{Log: l("frpc"), DB: db, Audit: au, Nodes: no, Instances: in, Servers: fs})
	tu := tunnel.New(tunnel.Deps{Log: l("tunnel"), DB: db, Secrets: box, Bus: bus, Audit: au, Servers: fs, Clients: fc, Instances: in, Gateway: no})
	lo := logs.New(logs.Deps{Log: l("logs"), Instances: in, Gateway: no})
	st := stats.New(stats.Deps{Log: l("stats"), DB: db, Bus: bus, Settings: se, Tunnels: tu, Gateway: no, Servers: fs, Nodes: no})
	tu.RegisterTrafficToday(func(ctx context.Context, ids []string) (map[string]*tunnel.TrafficAmount, error) {
		amounts, err := st.TunnelTrafficToday(ctx, ids)
		if err != nil {
			return nil, err
		}
		out := make(map[string]*tunnel.TrafficAmount, len(amounts))
		for id, v := range amounts {
			if v != nil {
				out[id] = &tunnel.TrafficAmount{In: v.BytesIn, Out: v.BytesOut}
			}
		}
		return out, nil
	})
	re := release.New(release.Deps{Log: l("release"), DB: db, Bus: bus, Audit: au, Settings: se, Instances: in, Gateway: no, Baseline: frpbin.Baseline, Upgrades: in})
	ba := backup.New(backup.Deps{Log: l("backup"), DB: db, Secrets: box, Bus: bus, Audit: au, Settings: se,
		DataDir: cfg.DataDir, KeyPath: cfg.KeyPath(), Dir: cfg.BackupDir(), Restart: restart, SensitiveOperationConfirmer: au, RestoreHooks: hooks})
	al := alert.New(alert.Deps{Log: l("alert"), DB: db, Secrets: box, Bus: bus, Audit: au, Nodes: no, Instances: in, Tunnels: tu, Stats: st, Settings: se,
		Orphans:     mapSource(in.OrphanInstances, func(v instance.OrphanRef) alert.OrphanRef { return alert.OrphanRef(v) }),
		Deployments: mapSource(in.LatestDeployments, deploymentAlert), Backups: backupAlertSource(ba.LatestOutcome),
		Upgrades: mapSource(re.UpgradeOutcomes, upgradeAlert)})
	rt := realtime.New(realtime.Deps{Log: l("realtime"), Bus: bus, Logs: lo, Sessions: au, PublicURL: cfg.PublicURL})
	au.SessionsRevoked = rt.RevokeSessions
	ov := overview.New(overview.Deps{Log: l("overview"), Nodes: no, Instances: in, Tunnels: tu, Stats: st, Alerts: al,
		Location: se, Schema: db, StartedAt: startedAt, Events: overviewEvents(no.RecentEvents)})

	in.RegisterRenderer(protocol.KindFRPS, fs)
	in.RegisterRenderer(protocol.KindFRPC, fc)
	in.RegisterAssets(re)
	if err := in.CheckUpgrade(context.Background()); err != nil {
		return nil, nil, nil, fmt.Errorf("组装设备升级: %w", err)
	}
	fc.RegisterProxies(tu)
	if err := lo.WireGateway(); err != nil {
		return nil, nil, nil, err
	}

	return au, agentAvailability{no, au.Initialized, ba.Restoring}, []httpapi.Module{au, se, no, in, fs, fc, tu, lo, st, re, al, ba, rt, ov, configimport.New(db, fs, fc, tu, au)}, nil
}

// Only the agent WebSocket uses this authenticator. Enrollment and other routes
// retain their own policies.
type agentAvailability struct {
	httpapi.AgentAuthenticator
	initialized func(context.Context) (bool, error)
	restoring   func() bool
}

func (a agentAvailability) AuthenticateAgent(r *http.Request) (httpapi.Principal, error) {
	unavailable := apierr.New(http.StatusServiceUnavailable, "agent_unavailable", "面板正在初始化或恢复，请稍后重连")
	if a.restoring() {
		return httpapi.Principal{}, unavailable
	}
	ready, err := a.initialized(r.Context())
	if err != nil {
		return httpapi.Principal{}, err
	}
	if !ready {
		return httpapi.Principal{}, unavailable
	}
	p, err := a.AgentAuthenticator.AuthenticateAgent(r)
	if a.restoring() {
		return httpapi.Principal{}, unavailable
	}
	return p, err
}

func serve(ctx context.Context, cancel context.CancelCauseFunc, addr string, h http.Handler, modules []httpapi.Module, log *slog.Logger) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return serveOn(ctx, cancel, ln, h, modules, log, shutdownTimeout)
}

func serveOn(ctx context.Context, cancel context.CancelCauseFunc, ln net.Listener, h http.Handler, modules []httpapi.Module, log *slog.Logger, drain time.Duration) error {
	// 请求使用独立的 context：停止时先让进行中的请求完成，再取消 WebSocket 等长连接。
	reqCtx, cancelRequests := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelRequests()
	// 不设 WriteTimeout：备份下载与 WebSocket 会长时间占用连接。
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
		BaseContext: func(net.Listener) context.Context { return reqCtx }}

	var wg sync.WaitGroup
	for _, m := range modules {
		if r, ok := m.(Runner); ok {
			wg.Go(func() {
				if err := r.Run(ctx); err != nil && ctx.Err() == nil {
					cancel(fmt.Errorf("后台任务 %T: %w", m, err))
				}
			})
		}
	}
	wg.Go(func() {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			cancel(err)
		}
	})
	log.Info("面板已启动", "listen", ln.Addr().String(), "version", version.Version)

	<-ctx.Done()
	log.Info("正在停止")
	stopCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), drain)
	defer stop()
	shutdownErr := srv.Shutdown(stopCtx)
	if shutdownErr != nil {
		log.Warn("HTTP 请求未能在停机期限内完成", "error", shutdownErr)
		srv.Close()
	}
	cancelRequests()
	wg.Wait()
	if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) {
		return cause
	}
	return shutdownErr
}
