package agent

import (
	"context"

	"github.com/dingding229/ZFrp/backend/internal/agent/frplog"
	"github.com/dingding229/ZFrp/backend/internal/agent/link"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/agent/supervisor"
)

func registerLogs(l *link.Link, s *supervisor.Supervisor) {
	service := frplog.New(s.LogSource)
	l.Capability(protocol.CapLogs)
	l.Handle(protocol.TypeLogsQuery, func(ctx context.Context, cmd protocol.Envelope, _ func(string)) (any, error) {
		return service.HandleQuery(ctx, cmd)
	})
	l.Handle(protocol.TypeLogsUnsubscribe, func(_ context.Context, cmd protocol.Envelope, _ func(string)) (any, error) {
		return nil, service.HandleUnsubscribe(cmd)
	})
	l.HandleTransient(protocol.TypeLogsSubscribe, func(ctx context.Context, cmd protocol.Envelope, send link.SessionSend) (any, func(bool), error) {
		after, err := service.HandleSubscribe(ctx, cmd, frplog.Sender(send))
		return nil, after, err
	})
}
