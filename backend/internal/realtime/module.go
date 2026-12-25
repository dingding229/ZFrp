// Package realtime 把事件总线转发给浏览器的 WebSocket。没有数据表。
package realtime

import (
	"context"
	"log/slog"
	"net/url"

	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
)

// LogStreamer 由 logs 模块实现，浏览器订阅实时日志时调用。send 不得阻塞；返回的函数用于停止。
type LogStreamer interface {
	StreamLogs(ctx context.Context, instanceID string, send func(lines any)) (stop func(), err error)
}

type Deps struct {
	Log  *slog.Logger
	Bus  *events.Bus
	Logs LogStreamer
	// PublicURL 用于核对 WebSocket 的 Origin，规则见 docs/architecture.md 的“对外地址”。
	PublicURL *url.URL
}

type Module struct{ Deps }

func New(d Deps) *Module { return &Module{d} }

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /ws", httpapi.Admin, httpapi.Todo("realtime.connect"))
}
