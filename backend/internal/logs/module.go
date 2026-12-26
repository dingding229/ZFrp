// Package logs queries agent-local logs and multiplexes transient device streams.
package logs

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/id"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/realtime"
)

type InstanceLookup interface {
	Get(context.Context, string) (instance.Instance, error)
}
type Gateway interface {
	Call(context.Context, string, protocol.Type, any) (protocol.Envelope, error)
	Handle(protocol.Type, node.MessageHandler)
	OnConnect(node.ConnectHandler)
}
type Deps struct {
	Log       *slog.Logger
	Instances InstanceLookup
	Gateway   Gateway
}

type Module struct {
	Deps
	mu           sync.Mutex
	wired        bool
	running      int
	history      chan struct{}
	querying     map[string]chan struct{}
	historyWait  chan struct{}
	active       map[string]*stream
	byID         map[string]*stream
	unknown      map[string]time.Time
	unknownSlots chan struct{}
	lastInvalid  time.Time
}

const (
	maxStreams       = 128
	callTimeout      = 5 * time.Second
	queryWait        = 350 * time.Millisecond
	maxChunkBytes    = 256 << 10
	maxPendingBytes  = maxChunkBytes
	maxPendingChunks = 16
)

type stream struct {
	node, instance, id string
	epoch              uint64
	ready, closed      bool
	wake               chan struct{}
	listeners          map[*listener]struct{}
	pending            []json.RawMessage
	pendingBytes       int
	lost               int
	lostEpoch          string
}

type listener struct{ notify func(realtime.LogNotice) }

var _ realtime.LogStreamer = (*Module)(nil)

func New(d Deps) *Module {
	return &Module{Deps: d, history: make(chan struct{}, 16), querying: make(map[string]chan struct{}), historyWait: make(chan struct{}, 16), active: make(map[string]*stream), byID: make(map[string]*stream), unknown: make(map[string]time.Time), unknownSlots: make(chan struct{}, 8)}
}

// WireGateway is called once by app before starting gateway or HTTP handling.
// O1 OnConnect must run once per new, registered connection; it must not hold up
// reception of the asynchronous Call result.
func (m *Module) WireGateway() error {
	if m.Gateway == nil {
		return apierr.NotImplemented("logs.gateway")
	}
	if m.wired {
		return nil
	}
	m.Gateway.Handle(protocol.TypeLogChunk, m.onChunk)
	m.Gateway.Handle(protocol.TypeLogsEnded, m.onEnded)
	m.Gateway.OnConnect(m.onConnect)
	m.wired = true
	return nil
}

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /instances/{id}/logs", httpapi.Admin, m.query)
}

type publicLine struct {
	ID    string     `json:"id"`
	Pos   string     `json:"pos"`
	Time  *time.Time `json:"time"`
	Level string     `json:"level"`
	Text  string     `json:"text"`
}

func publicLines(lines []protocol.LogLine) []publicLine {
	out := make([]publicLine, len(lines))
	for i, l := range lines {
		out[i] = publicLine{l.ID, l.Pos, l.Time, l.Level, l.Text}
	}
	return out
}

type publicChunk struct {
	PosEpoch string                `json:"pos_epoch"`
	Covered  *protocol.LogCoverage `json:"covered"`
	Lines    []publicLine          `json:"lines"`
	Dropped  int                   `json:"dropped"`
}

func (m *Module) locate(ctx context.Context, instanceID string) (instance.Instance, error) {
	if !m.wired || m.Instances == nil {
		return instance.Instance{}, apierr.NotImplemented("logs.gateway")
	}
	return m.Instances.Get(ctx, instanceID)
}
func (m *Module) call(ctx context.Context, nodeID string, t protocol.Type, p any) (protocol.Envelope, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	e, err := m.Gateway.Call(ctx, nodeID, t, p)
	if err != nil {
		return e, agentError(err)
	}
	if e.Error != nil {
		return e, agentError(e.Error)
	}
	return e, nil
}
func agentError(err error) error {
	var pe *protocol.Error
	if errors.As(err, &pe) {
		switch pe.Code {
		case protocol.ErrInstanceNotFound:
			return apierr.NotFound("实例")
		case protocol.ErrInvalid:
			return apierr.Validation()
		case protocol.ErrLogSecretsUnavailable:
			return logSecretsError()
		case protocol.ErrUnsupported:
			return apierr.New(502, "unsupported", "节点不支持读取日志")
		default:
			return apierr.New(502, "agent_error", "节点未能读取日志")
		}
	}
	// Never expose the upstream error detail on an asynchronous subscription.
	var ae *apierr.Error
	if errors.As(err, &ae) {
		switch ae.Code {
		case "node_offline":
			return apierr.Conflict("node_offline", "节点离线")
		case "node_timeout":
			return apierr.New(504, "node_timeout", "节点没有及时响应")
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return apierr.New(504, "node_timeout", "节点没有及时响应")
	}
	return apierr.New(502, "agent_error", "节点未能读取日志")
}
func logSecretsError() error {
	return apierr.New(502, string(protocol.ErrLogSecretsUnavailable), "设备的历史日志凭据损坏或不可用，已停用该实例的日志读取")
}

func validLevel(s string) bool {
	switch s {
	case "", "trace", "debug", "info", "warn", "error":
		return true
	}
	return false
}

// A pending request waits briefly for the instance, without occupying an
// active query slot. Keep pending requests globally bounded too.
func (m *Module) acquireQuery(ctx context.Context, id string) (func(), error) {
	var deadline *time.Timer
	defer func() {
		if deadline != nil {
			deadline.Stop()
			<-m.historyWait
		}
	}()
	limited := func() error { return apierr.New(429, "rate_limited", "该实例的日志查询仍在进行") }
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		m.mu.Lock()
		running := m.querying[id]
		if running == nil {
			done := make(chan struct{})
			m.querying[id] = done
			m.mu.Unlock()
			return func() { m.mu.Lock(); delete(m.querying, id); close(done); m.mu.Unlock() }, nil
		}
		m.mu.Unlock()
		if deadline == nil {
			select {
			case m.historyWait <- struct{}{}:
				deadline = time.NewTimer(queryWait)
			default:
				return nil, limited()
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return nil, limited()
		case <-running:
		}
	}
}

func (m *Module) query(w http.ResponseWriter, r *http.Request) error {
	q, err := parseQuery(r)
	if err != nil {
		return err
	}
	release, err := m.acquireQuery(r.Context(), q.InstanceID)
	if err != nil {
		return err
	}
	defer release()
	select {
	case m.history <- struct{}{}:
		defer func() { <-m.history }()
	default:
		return apierr.New(429, "rate_limited", "查询过多")
	}
	in, err := m.locate(r.Context(), q.InstanceID)
	if err != nil {
		return err
	}
	e, err := m.call(r.Context(), in.NodeID, protocol.TypeLogsQuery, q)
	if err != nil {
		return err
	}
	result, err := protocol.Decode[protocol.LogsResult](e)
	if err != nil || len(result.Lines) > q.Limit || len(result.NextCursor) > 256 || !validLines(result.Lines) || !validCoverage(result.PosEpoch, result.Covered, result.Lines) {
		return apierr.New(502, "agent_error", "节点返回无效日志")
	}
	var cursor *string
	if result.NextCursor != "" {
		cursor = &result.NextCursor
	}
	return httpapi.WriteJSON(w, 200, struct {
		Lines    []publicLine          `json:"lines"`
		Next     *string               `json:"next_cursor"`
		PosEpoch string                `json:"pos_epoch"`
		Covered  *protocol.LogCoverage `json:"covered"`
	}{publicLines(result.Lines), cursor, result.PosEpoch, result.Covered})
}
func parseQuery(r *http.Request) (protocol.LogsQuery, error) {
	q := protocol.LogsQuery{InstanceID: r.PathValue("id"), Limit: 200}
	v, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return q, apierr.Validation()
	}
	for _, key := range []string{"limit", "cursor", "level", "q"} {
		if len(v[key]) > 1 {
			return q, apierr.Validation(apierr.FieldError{Field: key, Code: "duplicate", Message: "只能指定一次"})
		}
	}
	if v.Has("limit") {
		q.Limit, err = strconv.Atoi(v.Get("limit"))
		if err != nil || q.Limit < 1 || q.Limit > 1000 {
			return q, apierr.Validation(apierr.FieldError{Field: "limit", Code: "out_of_range", Message: "取值范围为 1 至 1000"})
		}
	}
	q.Cursor, q.Level, q.Contains = v.Get("cursor"), v.Get("level"), v.Get("q")
	if !validLevel(q.Level) || !utf8.ValidString(q.Contains) || utf8.RuneCountInString(q.Contains) > 200 || len(q.Cursor) > 256 {
		return q, apierr.Validation()
	}
	return q, nil
}
func validLines(lines []protocol.LogLine) bool {
	for _, l := range lines {
		if len(l.ID) == 0 || len(l.ID) > 128 || len(l.Text) > 8192 || !validLevel(l.Level) || !validPos(l.Pos) {
			return false
		}
	}
	return true
}

func (m *Module) StreamLogs(ctx context.Context, instanceID string, notify func(realtime.LogNotice)) (func(), error) {
	in, err := m.locate(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.active[instanceID]
	if s == nil {
		if m.running >= maxStreams {
			return nil, apierr.New(429, "rate_limited", "设备日志订阅过多")
		}
		s = &stream{node: in.NodeID, instance: instanceID, wake: make(chan struct{}, 1), listeners: make(map[*listener]struct{})}
		m.active[instanceID] = s
		m.running++
		go m.run(s)
	}
	l := &listener{notify: notify}
	s.listeners[l] = struct{}{}
	if s.ready {
		notify(realtime.LogNotice{Ready: true})
	}
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(s.listeners, l)
		if len(s.listeners) == 0 {
			m.close(s)
		}
	}, nil
}

func validPos(v string) bool {
	if len(v) != 32 {
		return false
	}
	for _, c := range v {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func validCoverage(epoch string, covered *protocol.LogCoverage, lines []protocol.LogLine) bool {
	if epoch == "" || len(epoch) > 128 {
		return false
	}
	if covered == nil {
		return true
	}
	if !validPos(covered.Start) || !validPos(covered.End) || covered.Start > covered.End {
		return false
	}
	for _, line := range lines {
		if line.Pos < covered.Start || line.Pos >= covered.End {
			return false
		}
	}
	return true
}

func (m *Module) close(s *stream) {
	if s.closed {
		return
	}
	s.closed = true
	delete(m.active, s.instance)
	delete(m.byID, s.id)
	s.pending = nil
	s.pendingBytes = 0
	s.lost = 0
	s.lostEpoch = ""
	signal(s.wake)
}
func signal(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

func (m *Module) onConnect(_ context.Context, nodeID string, _ protocol.Hello) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.active {
		if s.node != nodeID {
			continue
		}
		s.epoch++
		s.ready = false
		delete(m.byID, s.id)
		s.pending = nil
		s.pendingBytes = 0
		s.lost = 0
		s.lostEpoch = ""
		signal(s.wake)
	}
	return nil
}

func (m *Module) run(s *stream) {
	defer func() { m.mu.Lock(); m.running--; m.mu.Unlock() }()
	for {
		m.mu.Lock()
		if s.closed {
			m.mu.Unlock()
			return
		}
		epoch := s.epoch
		subID := id.New("sub")
		s.id = subID
		m.byID[subID] = s
		m.mu.Unlock()
		_, err := m.call(context.Background(), s.node, protocol.TypeLogsSubscribe, protocol.LogsSubscribe{InstanceID: s.instance, SubscriptionID: subID})
		m.mu.Lock()
		if !s.closed && s.epoch == epoch {
			if err != nil {
				for l := range s.listeners {
					l.notify(realtime.LogNotice{Err: err})
				}
				clear(s.listeners)
				m.close(s)
			} else {
				s.ready = true
				for l := range s.listeners {
					l.notify(realtime.LogNotice{Ready: true})
				}
				for _, payload := range s.pending {
					s.broadcast(payload)
				}
				if s.lost > 0 {
					payload, _ := json.Marshal(publicChunk{Lines: []publicLine{}, Dropped: s.lost, PosEpoch: s.lostEpoch})
					s.broadcast(payload)
				}
				s.pending = nil
				s.pendingBytes = 0
				s.lost = 0
				s.lostEpoch = ""
			}
		}
		for !s.closed && s.epoch == epoch {
			m.mu.Unlock()
			<-s.wake
			m.mu.Lock()
		}
		closed := s.closed
		m.mu.Unlock()
		// A new connection can accept the command before OnConnect bumps the
		// epoch. Clean up the old ID even after a timeout or generation change.
		m.unsubscribe(s.node, subID)
		if closed {
			return
		}
	}
}

func (s *stream) broadcast(payload json.RawMessage) {
	for l := range s.listeners {
		l.notify(realtime.LogNotice{Chunk: payload})
	}
}

func (m *Module) unsubscribe(nodeID, subID string) {
	_, _ = m.call(context.Background(), nodeID, protocol.TypeLogsUnsubscribe, protocol.LogsUnsubscribe{SubscriptionID: subID})
}

// Called under mu. Recovery is bounded per node, globally, and does not block
// the gateway reader: the unsubscription result is read on that same path.
func (m *Module) unknownChunk(nodeID, subID string) {
	if !strings.HasPrefix(subID, "sub_") || len(subID) > 128 {
		return
	}
	now := time.Now()
	if now.Before(m.unknown[nodeID]) {
		return
	}
	for n, until := range m.unknown {
		if !now.Before(until) {
			delete(m.unknown, n)
		}
	}
	if len(m.unknown) >= maxStreams {
		return
	}
	select {
	case m.unknownSlots <- struct{}{}:
		m.unknown[nodeID] = now.Add(time.Second)
		go func() { defer func() { <-m.unknownSlots }(); m.unsubscribe(nodeID, subID) }()
	default:
	}
}
func (m *Module) invalidChunk() {
	m.mu.Lock()
	if m.Log == nil || time.Since(m.lastInvalid) < time.Second {
		m.mu.Unlock()
		return
	}
	m.lastInvalid = time.Now()
	m.mu.Unlock()
	m.Log.Warn("discarded malformed or oversized agent log chunk")
}

func (m *Module) onEnded(_ context.Context, nodeID string, e protocol.Envelope) error {
	if len(e.Payload) > 1024 {
		return nil
	}
	ended, err := protocol.Decode[protocol.LogsEnded](e)
	if err != nil || ended.Code != protocol.LogsReadFailed {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.byID[ended.SubscriptionID]
	if s == nil || s.node != nodeID {
		return nil
	}
	if ended.Reason == protocol.ErrLogSecretsUnavailable {
		err = logSecretsError()
	} else {
		err = apierr.New(502, protocol.LogsReadFailed, "设备持续无法读取日志，已停止订阅")
	}
	for l := range s.listeners {
		l.notify(realtime.LogNotice{Err: err})
	}
	clear(s.listeners)
	m.close(s)
	return nil
}

func (m *Module) onChunk(_ context.Context, nodeID string, e protocol.Envelope) error {
	if len(e.Payload) > maxChunkBytes {
		m.invalidChunk()
		return nil
	}
	c, err := protocol.Decode[protocol.LogChunk](e)
	if err != nil || c.SubscriptionID == "" || len(c.SubscriptionID) > 128 || len(c.Lines) > 200 || c.Dropped < 0 || !validLines(c.Lines) {
		m.invalidChunk()
		return nil
	}
	if c.Dropped > 0 {
		c.Covered = nil
	}
	if !validCoverage(c.PosEpoch, c.Covered, c.Lines) {
		m.invalidChunk()
		return nil
	}
	p, err := json.Marshal(publicChunk{Lines: publicLines(c.Lines), Dropped: c.Dropped, PosEpoch: c.PosEpoch, Covered: c.Covered})
	if err != nil || len(p) > maxChunkBytes {
		m.invalidChunk()
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.byID[c.SubscriptionID]
	if s == nil {
		m.unknownChunk(nodeID, c.SubscriptionID)
		return nil
	}
	if s.node != nodeID {
		return nil
	}
	if s.ready {
		s.broadcast(p)
	} else if len(s.pending) < maxPendingChunks && len(p) <= maxPendingBytes-s.pendingBytes && s.lost == 0 {
		s.pending = append(s.pending, p)
		s.pendingBytes += len(p)
	} else {
		s.lostEpoch = c.PosEpoch
		s.lost += max(1, min(c.Dropped, 1<<29)+len(c.Lines))
		s.lost = min(s.lost, 1<<30)
	}
	return nil
}
