// Package instance 管理 frp 进程实例的期望状态、配置修订与下发。数据表：instances、orphan_instances、config_revisions。
package instance

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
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
	Deleting        bool       // 等待 agent 确认移除
	DeletingAt      *time.Time // 开始删除的时间
	StatusAt        *time.Time
}

// Sync 与 openapi 中的 Sync 对应。已登记但尚未分配修订的改动也算 pending，
// 因此判断是否生效应看 Status，不要自行比较修订号。
type Sync struct {
	Status          string     `json:"status"` // synced、pending、applying、failed
	LatestRevision  int64      `json:"latest_revision"`
	AppliedRevision int64      `json:"applied_revision"`
	Error           string     `json:"error,omitempty"`
	Stage           string     `json:"stage,omitempty"`
	StageAt         *time.Time `json:"stage_at,omitempty"`
}

type NewInstance struct {
	NodeID       string
	Kind         protocol.Kind
	Name         string
	Version      string
	InitialState protocol.DesiredState // 默认为 running。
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

// EventRecorder 由 node 模块实现，写入面板自己产生的节点事件。Gateway 未实现它时只记日志。
type EventRecorder interface {
	RecordEvent(ctx context.Context, nodeID string, e protocol.Event) error
}

// NodeRevoker 由 node 模块实现，供解除管理使用。Gateway 未实现它时该接口返回 501。
type NodeRevoker interface {
	// RevokeNode 在调用方的事务中吊销节点的全部凭证，并结束它全部未结束的命令：不再重发，也不交付结果。
	// after 在提交后调用，断开现有连接。
	RevokeNode(ctx context.Context, q store.Querier, nodeID string) (after func(), err error)
}

type Service interface {
	Get(ctx context.Context, id string) (Instance, error)
	List(ctx context.Context) ([]Instance, error)
	// Lookup 与 Get 相同，但可在事务中调用，且不含 NodeName。
	Lookup(ctx context.Context, q store.Querier, id string) (Instance, error)
	// Create、Delete 在调用方的事务中执行。Delete 等 agent 确认移除后才真正删除行。
	Create(ctx context.Context, q store.Querier, in NewInstance) (Instance, error)
	Delete(ctx context.Context, q store.Querier, id string) error
	Rename(ctx context.Context, q store.Querier, id, name string) error
	// View 生成 openapi 中的 Instance，供 frps、frpc 的响应使用。
	View(i Instance) View
	// RunningConfig 返回设备正在使用的 frp 配置，没有生效的配置或已停止时为空。它可能与最新的期望不同。
	RunningConfig(ctx context.Context, q store.Querier, id string) (string, error)
	// RequestDeploy 在事务中登记“需要下发”。短时间内的多次请求合并为一个修订。
	RequestDeploy(ctx context.Context, q store.Querier, instanceID, reason string) error
	// Upgrade 切换 frp 版本，进度通过 events.UpgradeChanged 与 node.Gateway 上报。
	// 在调用方的事务中写入设备命令并返回其 ID，供升级任务对应命令结果。命令有效期 1 小时。
	//
	// desired_version 由本模块维护：写入成功结果时在同一事务中更新；失败、回退或过期结果不直接改它。
	// 调用方不得自行修改它，否则之后的普通下发会使用没有验证过的版本。
	CheckUpgrade(ctx context.Context) error
	Upgrade(ctx context.Context, q store.Querier, jobID, instanceID, version string) (commandID string, err error)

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

type Module struct {
	Deps
	renderers     map[protocol.Kind]Renderer
	assets        AssetResolver
	atomicUpgrade bool
	wake          chan struct{}

	mu     sync.Mutex
	nudged map[string]time.Time // 各实例最近一次纠正期望状态的时间

	stageMu sync.RWMutex
	stages  map[string]applyStage
}

var _ Service = (*Module)(nil)

func New(d Deps) *Module {
	m := &Module{Deps: d, renderers: map[protocol.Kind]Renderer{}, wake: make(chan struct{}, 1), nudged: map[string]time.Time{}, stages: map[string]applyStage{}}
	d.Gateway.Handle(protocol.TypeResult, m.onResult)
	d.Gateway.Handle(protocol.TypeProgress, m.onProgress)
	d.Gateway.Handle(protocol.TypeInstanceStatus, m.onStatus)
	d.Gateway.OnConnect(m.onConnect)
	if registrar, ok := d.Gateway.(interface {
		HandleUpgradeResult(node.UpgradeResultHandler)
	}); ok {
		registrar.HandleUpgradeResult(m.onUpgradeResult)
		m.atomicUpgrade = true
	}
	return m
}

func (m *Module) RegisterRenderer(kind protocol.Kind, r Renderer) { m.renderers[kind] = r }
func (m *Module) RegisterAssets(a AssetResolver)                  { m.assets = a }

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /instances", httpapi.Admin, m.handleList)
	r.Handle("GET /instances/{id}", httpapi.Admin, m.handleGet)
	r.Handle("POST /instances/{id}/control", httpapi.Admin, m.handleControl)
	r.Handle("POST /instances/{id}/redeploy", httpapi.Admin, m.handleRedeploy)
	r.Handle("GET /instances/{id}/revisions", httpapi.Admin, m.handleRevisions)
	r.Handle("GET /instances/{id}/revisions/{revision}", httpapi.Admin, m.handleRevision)
	r.Handle("GET /nodes/{id}/orphans", httpapi.Admin, m.handleOrphans)
	r.Handle("DELETE /nodes/{id}/orphans/{instance_id}", httpapi.Admin, m.handleRemoveOrphan)
	r.Handle("POST /nodes/{id}/detach", httpapi.Admin, m.handleDetach)
}
