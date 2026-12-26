package link

import (
	"context"
	"errors"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/id"
)

// SessionSend sends on the connection that received the command, subject to
// both the caller's context and the lifetime and write deadline of that session.
type SessionSend func(context.Context, protocol.Type, any) error

// TransientCommandFunc handles a non-durable command. sessionCtx lives until
// disconnect, not just until result. If err is nil, afterResult (if present)
// is invoked once, true only after the successful result is written.
type TransientCommandFunc func(sessionCtx context.Context, cmd protocol.Envelope, send SessionSend) (payload any, afterResult func(written bool), err error)

// HandleTransient registers a non-durable handler before Run. Returns are
// never persisted. Subscribe and unsubscribe are serialized even when one uses
// Handle and the other HandleTransient; logs.query uses the query pool.
func (l *Link) HandleTransient(t protocol.Type, h TransientCommandFunc) {
	if !t.IsCommand() || t.Durable() {
		panic("HandleTransient requires a non-durable command type")
	}
	if h == nil {
		delete(l.transient, t)
	} else {
		l.transient[t] = h
	}
	delete(l.handlers, t)
}

func (s *session) sendBound(ctx context.Context, t protocol.Type, payload any) error {
	e, err := protocol.NewEnvelope(id.New("msg"), t, "", payload)
	if err != nil {
		return err
	}
	_, err = s.writeContext(ctx, e)
	return err
}

func (s *session) runTransient(cmd protocol.Envelope) {
	if s.ctx.Err() != nil {
		return
	}
	h := s.l.transient[cmd.Type]
	if h == nil {
		r, _ := s.l.call(s.ctx, cmd)
		s.trySend(r)
		return
	}
	var after func(bool)
	written := false
	defer func() {
		if after != nil {
			defer s.afterTransient(cmd, after, written)
		}
		if v := recover(); v != nil {
			s.l.log.Error("执行命令时发生 panic", "id", cmd.ID, "type", cmd.Type, "panic", v)
			s.trySend(newResult(cmd.ID, nil, internalResultError()))
		}
	}()
	payload, callback, err := h(s.ctx, cmd, s.sendBound)
	var pe *protocol.Error
	if err == nil {
		after = callback
	} else if !errors.As(err, &pe) {
		s.l.log.Error("执行命令失败", "id", cmd.ID, "type", cmd.Type, "error", err)
		pe = internalResultError()
	}
	result := newResult(cmd.ID, payload, pe)
	original, writeErr := s.writeContext(s.ctx, result)
	if writeErr != nil && s.ctx.Err() == nil {
		s.l.log.Warn("发送消息失败", "type", result.Type, "error", writeErr)
	}
	written = original && result.Error == nil
}

func internalResultError() *protocol.Error {
	return &protocol.Error{Code: protocol.ErrInternal, Message: "agent 内部错误，详见设备上的日志"}
}

// A module panic in its notification must not stop the connection or the queue.
func (s *session) afterTransient(cmd protocol.Envelope, after func(bool), written bool) {
	defer func() {
		if v := recover(); v != nil {
			s.l.log.Error("命令结果回调发生 panic", "id", cmd.ID, "type", cmd.Type, "panic", v)
		}
	}()
	after(written)
}
