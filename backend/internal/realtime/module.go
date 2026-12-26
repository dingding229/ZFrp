// Package realtime forwards change notifications and scoped log streams to browsers.
package realtime

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
)

// LogNotice is either an acknowledgement, an error ending the subscription, or a
// pre-encoded, bounded log chunk. Acknowledgements precede chunks, including on reconnect.
type LogNotice struct {
	Ready bool
	Err   error
	Chunk json.RawMessage
}

// LogStreamer validates the instance and registers a nonblocking callback. stop
// removes the subscription. Callbacks for one subscription are serialized.
type LogStreamer interface {
	StreamLogs(context.Context, string, func(LogNotice)) (stop func(), err error)
}

// SessionChecker is implemented by auth.Module. It must check current persisted
// state without refreshing last activity or extending expiry.
type SessionChecker interface {
	SessionValid(context.Context, string) (bool, error)
}

type Deps struct {
	Log       *slog.Logger
	Bus       *events.Bus
	Logs      LogStreamer
	Sessions  SessionChecker
	PublicURL *url.URL
}

const (
	maxConnections        = 64
	maxSessionConnections = 4
	maxSessionTopics      = 100
	maxTopics             = 50
	maxMessage            = 16 << 10
	maxChunk              = 256 << 10
	queueLength           = 16
	outboundLength        = queueLength + maxTopics
	clientQueueBytes      = 512 << 10
	globalQueueBytes      = 16 << 20
	writeTimeout          = 5 * time.Second
)

type usage struct{ connections, topics int }
type Module struct {
	Deps
	mu       sync.Mutex
	total    int
	sessions map[string]usage
	watchers map[string]map[chan struct{}]struct{}
	interval time.Duration
	queued   atomic.Int64
}

func New(d Deps) *Module {
	return &Module{Deps: d, sessions: make(map[string]usage), watchers: make(map[string]map[chan struct{}]struct{}), interval: 30 * time.Second}
}
func (m *Module) Routes(r httpapi.Router) { r.Handle("GET /ws", httpapi.Admin, m.connect) }

func allowedOrigin(r *http.Request, public *url.URL) bool {
	origins := r.Header.Values("Origin")
	if len(origins) != 1 || origins[0] == "" || strings.ContainsAny(origins[0], " ,\t\r\n") {
		return false
	}
	sites := r.Header.Values("Sec-Fetch-Site")
	if len(sites) > 0 && (len(sites) != 1 || sites[0] != "same-origin") {
		return false
	}
	u, err := url.Parse(origins[0])
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil ||
		u.Path != "" || u.RawQuery != "" || u.ForceQuery || strings.Contains(origins[0], "#") {
		return false
	}
	if public != nil {
		return origins[0] == public.String()
	}
	return strings.EqualFold(u.Host, r.Host)
}

func (m *Module) acquire(sid string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	u := m.sessions[sid]
	if m.total >= maxConnections || u.connections >= maxSessionConnections {
		return false
	}
	u.connections++
	m.total++
	m.sessions[sid] = u
	return true
}
func (m *Module) release(sid string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u := m.sessions[sid]
	u.connections--
	m.total--
	if u.connections == 0 {
		delete(m.sessions, sid)
	} else {
		m.sessions[sid] = u
	}
}
func (m *Module) changeTopics(sid string, delta int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	u := m.sessions[sid]
	if u.topics+delta > maxSessionTopics {
		return false
	}
	u.topics += delta
	m.sessions[sid] = u
	return true
}

// RevokeSessions notifies only affected connections. This path is separate
// from the browser event bus and cannot drop a notification on overflow.
func (m *Module) RevokeSessions(ids []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, sid := range ids {
		for ch := range m.watchers[sid] {
			close(ch)
		}
		delete(m.watchers, sid)
	}
}

func (m *Module) watchSession(sid string) (chan struct{}, func()) {
	ch := make(chan struct{})
	m.mu.Lock()
	if m.watchers[sid] == nil {
		m.watchers[sid] = make(map[chan struct{}]struct{})
	}
	m.watchers[sid][ch] = struct{}{}
	m.mu.Unlock()
	return ch, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.watchers[sid], ch)
		if len(m.watchers[sid]) == 0 {
			delete(m.watchers, sid)
		}
	}
}

func (m *Module) sessionValid(ctx context.Context, sid string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return m.Sessions.SessionValid(ctx, sid)
}

func (m *Module) connect(w http.ResponseWriter, r *http.Request) error {
	if !allowedOrigin(r, m.PublicURL) {
		return apierr.New(403, "forbidden", "WebSocket Origin 不受信任")
	}
	sid := httpapi.PrincipalFrom(r.Context()).SessionID
	if sid == "" {
		return apierr.Unauthorized()
	}
	if m.Sessions == nil {
		return apierr.NotImplemented("realtime.session_check")
	}
	if !m.acquire(sid) {
		return apierr.New(429, "rate_limited", "WebSocket 连接过多")
	}
	defer m.release(sid)
	// Register before checking persisted validity to cover a concurrent commit.
	revoked, unwatch := m.watchSession(sid)
	defer unwatch()
	if ok, err := m.sessionValid(r.Context(), sid); err != nil {
		return apierr.From(err)
	} else if !ok {
		return apierr.Unauthorized()
	}
	// Accept otherwise allows missing Origin and trusts Host before the configured
	// public origin; it also rejects valid connections through Host-rewriting proxies.
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return nil
	}
	defer ws.CloseNow()
	ws.SetReadLimit(maxMessage)
	c := &client{module: m, sid: sid, out: make(chan outgoing, outboundLength), slow: make(chan struct{}, 1), topics: make(map[string]*subscription)}
	c.serve(r.Context(), ws, revoked)
	return nil
}

var ordinary = map[string]bool{
	string(events.NodeChanged): true, string(events.InstanceChanged): true, string(events.TunnelChanged): true,
	string(events.RevisionChanged): true, string(events.UpgradeChanged): true, string(events.TrafficUpdated): true,
	string(events.AlertChanged): true, string(events.BackupChanged): true, string(events.NodeEvent): true,
}

type request struct {
	Type      string   `json:"type"`
	Topics    []string `json:"topics"`
	RequestID string   `json:"request_id"`
}
type failure struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}
type message struct {
	Type      string          `json:"type"`
	Topic     string          `json:"topic,omitempty"`
	RequestID string          `json:"request_id,omitempty"`
	EntityID  string          `json:"entity_id,omitempty"`
	At        *time.Time      `json:"at,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
	Error     *failure        `json:"error,omitempty"`
}
type outgoing struct {
	message
	guard *subscription
	bytes int64
}
type subscription struct {
	active    atomic.Bool
	ended     atomic.Bool
	delivered atomic.Bool
	stop      func()
}
type client struct {
	module *Module
	sid    string
	out    chan outgoing
	slow   chan struct{}
	mu     sync.Mutex
	topics map[string]*subscription
	queued atomic.Int64
	chunks atomic.Int32
}

func reserve(counter *atomic.Int64, n, max int64) bool {
	for {
		old := counter.Load()
		if n > max-old {
			return false
		}
		if counter.CompareAndSwap(old, old+n) {
			return true
		}
	}
}
func (c *client) send(m message, s *subscription) {
	if s != nil && !s.active.Load() {
		return
	}
	n := int64(len(m.Data))
	if n > maxChunk {
		c.overloaded()
		return
	}
	q := outgoing{message: m, guard: s, bytes: n}
	if n != 0 {
		// Keep space for a whole subscribe request's acknowledgements, in the
		// same FIFO as data so control messages never reorder a subscription.
		if c.chunks.Add(1) > queueLength {
			c.chunks.Add(-1)
			c.overloaded()
			return
		}
		if !reserve(&c.queued, n, clientQueueBytes) {
			c.chunks.Add(-1)
			c.overloaded()
			return
		}
		if c.module != nil && !reserve(&c.module.queued, n, globalQueueBytes) {
			c.queued.Add(-n)
			c.chunks.Add(-1)
			c.overloaded()
			return
		}
	}
	select {
	case c.out <- q:
	default:
		c.release(q)
		c.overloaded()
	}
}
func (c *client) release(q outgoing) {
	if q.bytes == 0 {
		return
	}
	c.queued.Add(-q.bytes)
	if c.module != nil {
		c.module.queued.Add(-q.bytes)
	}
	c.chunks.Add(-1)
}
func (c *client) overloaded() {
	select {
	case c.slow <- struct{}{}:
	default:
	}
}
func errorMessage(topic, requestID string, err error) message {
	e := apierr.From(err)
	return message{Type: "error", Topic: topic, RequestID: requestID, Error: &failure{e.Code, e.Message}}
}
func write(ctx context.Context, ws *websocket.Conn, m message) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return ws.Write(ctx, websocket.MessageText, data)
}

func (c *client) serve(parent context.Context, ws *websocket.Conn, revoked <-chan struct{}) {
	closeRevoked := func() bool {
		select {
		case <-revoked:
			ws.Close(4401, "session expired or revoked")
			return true
		default:
			return false
		}
	}
	if closeRevoked() {
		return
	}
	if write(parent, ws, message{Type: "ready"}) != nil {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() { defer close(done); defer c.clear(); c.read(ctx, ws, revoked) }()
	defer func() {
		cancel()
		ws.CloseNow()
		<-done
		for {
			select {
			case q := <-c.out:
				c.release(q)
			default:
				return
			}
		}
	}()
	var bus <-chan events.Event
	var sub *events.Subscription
	if c.module.Bus != nil {
		sub = c.module.Bus.Subscribe(queueLength)
		defer sub.Close()
		bus = sub.C
	}
	tick := time.NewTicker(c.module.interval)
	defer tick.Stop()
	var dropped int64
	pingDone := make(chan error, 1)
	pingRunning := false
	for {
		if closeRevoked() {
			return
		}
		// Never let an always-ready outbound queue starve a detected overload.
		select {
		case <-c.slow:
			ws.Close(websocket.StatusTryAgainLater, "slow consumer")
			return
		default:
		}
		select {
		case <-revoked:
			closeRevoked()
			return
		case <-done:
			closeRevoked()
			return
		case <-ctx.Done():
			return
		case <-c.slow:
			ws.Close(websocket.StatusTryAgainLater, "slow consumer")
			return
		case q := <-c.out:
			if closeRevoked() {
				c.release(q)
				return
			}
			if q.guard != nil && !q.guard.active.Load() {
				c.release(q)
				continue
			}
			err := write(ctx, ws, q.message)
			c.release(q)
			if err != nil {
				return
			}
			if q.guard != nil && q.Type == "error" {
				q.guard.delivered.Store(true)
			}
		case e := <-bus:
			if closeRevoked() {
				return
			}
			if n := sub.Dropped(); n != dropped {
				dropped = n
				if write(ctx, ws, message{Type: "resync"}) != nil {
					return
				}
			}
			c.mu.Lock()
			s := c.topics[string(e.Topic)]
			c.mu.Unlock()
			if s != nil && ordinary[string(e.Topic)] && s.active.Load() {
				// Ordinary events are invalidation notices. Never forward arbitrary bus Data.
				if write(ctx, ws, message{Type: "event", Topic: string(e.Topic), EntityID: e.EntityID, At: &e.At}) != nil {
					return
				}
			}
		case <-tick.C:
			ok, err := c.module.sessionValid(ctx, c.sid)
			if err != nil {
				ws.Close(websocket.StatusInternalError, "session check failed")
				return
			}
			if !ok {
				ws.Close(4401, "session expired or revoked")
				return
			}
			if !pingRunning {
				pingRunning = true
				go func() {
					pctx, end := context.WithTimeout(ctx, writeTimeout)
					defer end()
					pingDone <- ws.Ping(pctx)
				}()
			}
		case err := <-pingDone:
			pingRunning = false
			if err != nil {
				return
			}
		}
	}
}

func logTopic(topic string) (string, bool) { return strings.CutPrefix(topic, "logs:") }
func validID(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for _, ch := range s {
		if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '_' || ch == '-') {
			return false
		}
	}
	return true
}
func (c *client) read(ctx context.Context, ws *websocket.Conn, revoked <-chan struct{}) {
	for {
		typ, b, err := ws.Read(ctx)
		if err != nil {
			return
		}
		select {
		case <-revoked:
			return
		default:
		}
		c.reap()
		var req request
		if typ != websocket.MessageText || !utf8.Valid(b) || json.Unmarshal(b, &req) != nil || len(req.Topics) == 0 || len(req.Topics) > maxTopics || (req.Type != "subscribe" && req.Type != "unsubscribe") {
			c.send(errorMessage("", "", apierr.Validation()), nil)
			continue
		}
		seen := make(map[string]bool, len(req.Topics))
		for _, topic := range req.Topics {
			if seen[topic] {
				continue
			}
			seen[topic] = true
			if req.Type == "unsubscribe" {
				c.remove(topic)
				continue
			}
			id, logs := logTopic(topic)
			if (!logs && !ordinary[topic]) || (logs && (!validID(id) || req.RequestID == "" || utf8.RuneCountInString(req.RequestID) > 64)) {
				c.send(errorMessage(topic, req.RequestID, apierr.Validation()), nil)
				continue
			}
			c.subscribe(ctx, topic, id, req.RequestID, logs)
		}
	}
}
func (c *client) subscribe(ctx context.Context, topic, id, rid string, logs bool) {
	c.mu.Lock()
	old := c.topics[topic]
	if old != nil && !logs {
		c.mu.Unlock()
		return
	}
	if old == nil && (len(c.topics) >= maxTopics || !c.module.changeTopics(c.sid, 1)) {
		c.mu.Unlock()
		c.send(errorMessage(topic, rid, apierr.New(429, "rate_limited", "订阅过多")), nil)
		return
	}
	s := &subscription{}
	s.active.Store(true)
	if old != nil {
		old.active.Store(false)
	}
	c.topics[topic] = s
	c.mu.Unlock()
	if !logs {
		return
	}
	// Register before stopping the previous callback to reuse the device stream.
	defer func() {
		if old != nil && old.stop != nil {
			old.stop()
		}
	}()
	notify := func(n LogNotice) {
		switch {
		case n.Err != nil:
			if s.ended.Swap(true) {
				return
			}
			c.send(errorMessage(topic, rid, n.Err), s)
		case s.ended.Load():
			return
		case n.Ready:
			c.send(message{Type: "subscribed", Topic: topic, RequestID: rid}, s)
		default:
			c.send(message{Type: "event", Topic: topic, EntityID: id, Data: n.Chunk}, s)
		}
	}
	if c.module.Logs == nil {
		notify(LogNotice{Err: apierr.NotImplemented("logs.stream")})
	} else {
		var err error
		s.stop, err = c.module.Logs.StreamLogs(ctx, id, notify)
		if err != nil {
			notify(LogNotice{Err: err})
		}
	}
}
func (c *client) reap() {
	// Keep the guard until the error is written, so an unsubscribe can still
	// invalidate a pending failure. Only the reader owns stop callbacks.
	c.mu.Lock()
	var ended []*subscription
	for topic, s := range c.topics {
		if s.delivered.Load() {
			s.active.Store(false)
			delete(c.topics, topic)
			ended = append(ended, s)
		}
	}
	c.mu.Unlock()
	if len(ended) > 0 {
		c.module.changeTopics(c.sid, -len(ended))
	}
	for _, s := range ended {
		if s.stop != nil {
			s.stop()
		}
	}
}
func (c *client) remove(topic string) {
	c.mu.Lock()
	s := c.topics[topic]
	if s != nil {
		s.active.Store(false)
		delete(c.topics, topic)
		c.module.changeTopics(c.sid, -1)
	}
	c.mu.Unlock()
	if s != nil && s.stop != nil {
		s.stop()
	}
}
func (c *client) clear() {
	// No other goroutine mutates the topics map.
	c.mu.Lock()
	topics := c.topics
	c.topics = nil
	for _, s := range topics {
		s.active.Store(false)
	}
	c.mu.Unlock()
	c.module.changeTopics(c.sid, -len(topics))
	for _, s := range topics {
		if s.stop != nil {
			s.stop()
		}
	}
}
