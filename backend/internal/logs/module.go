// Package logs 按需从 agent 读取 frp 日志并实时转发。日志保存在设备上，面板没有对应数据表。
package logs

import (
	"context"
	"log/slog"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/realtime"
)

type Deps struct {
	Log       *slog.Logger
	Instances instance.Service
	Gateway   node.Gateway
}

type Module struct{ Deps }

var _ realtime.LogStreamer = (*Module)(nil)

func New(d Deps) *Module { return &Module{d} }

func (m *Module) StreamLogs(context.Context, string, func(any)) (func(), error) {
	return nil, apierr.NotImplemented("logs.stream")
}

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /instances/{id}/logs", httpapi.Admin, httpapi.Todo("logs.query"))
}
