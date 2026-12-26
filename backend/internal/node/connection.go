package node

import "context"

// Connection is a comparable, panel-local identity for one agent connection.
// It can be retained across callbacks, but does not grant access to the connection.
type Connection struct {
	done <-chan struct{}
}

// Done closes when the connection ends or its work context is canceled.
// It does not close when an individual callback returns or reaches its deadline.
func (c Connection) Done() <-chan struct{} { return c.done }

// ConnectionFromContext returns the identity shared by OnConnect and Handle
// callbacks for this connection. The callback ctx is still required for writes
// and WithCurrentConnection; a retained Connection is not an authorization check.
func ConnectionFromContext(ctx context.Context) (Connection, bool) {
	s, _ := ctx.Value(scopeKey{}).(*scope)
	if s == nil {
		return Connection{}, false
	}
	return Connection{done: s.c.ctx.Done()}, true
}
