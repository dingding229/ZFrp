// Package instance 管理 frp 进程实例的期望状态、配置修订与下发。数据表：instances、orphan_instances、config_revisions。
package instance

import (
	"context"
	"log/slog"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

type Instance struct {
	ID              string
	NodeID          string
	NodeName        string
	Kind            protocol.Kind
	Name            string
	DesiredState    protocol.DesiredState
	DesiredVersion  string
	ActualState     string
	ActualVersion   string
	LatestRevision  int64
	AppliedRevision int64
	LastError       string
	Sync            Sync
	Deleting        bool // 等待 agent 确认移除
	StatusAt        *time.Time
}

// Sync 与 openapi 中的 Sync 对应。已登记但尚未分配修订的改动也算 pending，
// 因此判断是否生效应看 Status，不要自行比较修订号。
type Sync struct {
	Status          string `json:"status"` // synced、pending、applying、failed
	LatestRevision  int64  `json:"latest_revision"`
	AppliedRevision int64  `json:"applied_revision"`
	Error           string `json:"error,omitempty"`
}

type NewInstance struct {
	NodeID  string
	Kind    protocol.Kind
	Name    string
	Version string
}

// Rendered 是渲染结果。Config 为 frp JSON 配置，字段范围见 protocol.InstanceApply。
type Rendered struct {
	Config    string
	AuthToken string
	// DependsOn 非空时，若 LinkKey 与已生效修订不同，则等该实例的配置生效并运行后才下发。
	// frpc 用它等待 frps，避免更换 token 时先于 frps 切换而登录失败、被回滚。
	DependsOn string
	LinkKey   string
}

// Renderer 由 frps、frpc 模块实现，根据数据库当前内容生成配置。
type Renderer interface {
	Render(ctx context.Context, q store.Querier, instanceID string) (Rendered, error)
}

// AssetResolver 由 release 模块实现。
type AssetResolver interface {
	Resolve(ctx context.Context, version, os, arch string) (protocol.Asset, error)
}

type Service interface {
	Get(ctx context.Context, id string) (Instance, error)
	List(ctx context.Context) ([]Instance, error)
	// Create、Delete 在调用方的事务中执行。Delete 等 agent 确认移除后才真正删除行。
	Create(ctx context.Context, q store.Querier, in NewInstance) (Instance, error)
	Delete(ctx context.Context, q store.Querier, id string) error
	// RequestDeploy 在事务中登记“需要下发”。短时间内的多次请求合并为一个修订。
	RequestDeploy(ctx context.Context, q store.Querier, instanceID, reason string) error
	// Upgrade 切换 frp 版本，进度通过 events.UpgradeChanged 与 node.Gateway 上报。
	Upgrade(ctx context.Context, q store.Querier, jobID, instanceID, version string) error

	// 以下仅在启动阶段调用。
	RegisterRenderer(kind protocol.Kind, r Renderer)
	RegisterAssets(a AssetResolver)
}

type Deps struct {
	Log     *slog.Logger
	DB      *store.DB
	Secrets *secret.Box
	Bus     *events.Bus
	Audit   auth.Auditor
	Nodes   node.Service
	Gateway node.Gateway
}

type Module struct{ Deps }

var _ Service = (*Module)(nil)

func New(d Deps) *Module { return &Module{d} }

func (m *Module) Get(context.Context, string) (Instance, error) {
	return Instance{}, apierr.NotImplemented("instance.get")
}
func (m *Module) List(context.Context) ([]Instance, error) {
	return nil, apierr.NotImplemented("instance.list")
}
func (m *Module) Create(context.Context, store.Querier, NewInstance) (Instance, error) {
	return Instance{}, apierr.NotImplemented("instance.create")
}
func (m *Module) Delete(context.Context, store.Querier, string) error {
	return apierr.NotImplemented("instance.delete")
}
func (m *Module) RequestDeploy(context.Context, store.Querier, string, string) error {
	return apierr.NotImplemented("instance.deploy")
}
func (m *Module) Upgrade(context.Context, store.Querier, string, string, string) error {
	return apierr.NotImplemented("instance.upgrade")
}
func (m *Module) RegisterRenderer(protocol.Kind, Renderer) {}
func (m *Module) RegisterAssets(AssetResolver)             {}

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /instances", httpapi.Admin, httpapi.Todo("instance.list"))
	r.Handle("GET /instances/{id}", httpapi.Admin, httpapi.Todo("instance.get"))
	r.Handle("POST /instances/{id}/control", httpapi.Admin, httpapi.Todo("instance.control"))
	r.Handle("POST /instances/{id}/redeploy", httpapi.Admin, httpapi.Todo("instance.redeploy"))
	r.Handle("GET /nodes/{id}/orphans", httpapi.Admin, httpapi.Todo("instance.list_orphans"))
	r.Handle("DELETE /nodes/{id}/orphans/{instance_id}", httpapi.Admin, httpapi.Todo("instance.remove_orphan"))
	r.Handle("GET /instances/{id}/revisions", httpapi.Admin, httpapi.Todo("instance.list_revisions"))
	r.Handle("GET /instances/{id}/revisions/{revision}", httpapi.Admin, httpapi.Todo("instance.get_revision"))
}
