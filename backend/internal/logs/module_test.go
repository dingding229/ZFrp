package logs

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/realtime"
)

type where struct{}

func (where) Get(_ context.Context, name string) (instance.Instance, error) {
	if name == "missing" {
		return instance.Instance{}, apierr.NotFound("实例")
	}
	return instance.Instance{ID: name, NodeID: "node-one"}, nil
}

type answer struct {
	envelope protocol.Envelope
	err      error
}
type call struct {
	t     protocol.Type
	node  string
	data  any
	reply chan answer
}
type gateway struct {
	calls     chan call
	connected node.ConnectHandler
	chunk     node.MessageHandler
	ended     node.MessageHandler
}

func (g *gateway) Handle(t protocol.Type, f node.MessageHandler) {
	if t == protocol.TypeLogChunk {
		g.chunk = f
	} else if t == protocol.TypeLogsEnded {
		g.ended = f
	}
}
func (g *gateway) OnConnect(f node.ConnectHandler) { g.connected = f }
func (g *gateway) Call(ctx context.Context, id string, t protocol.Type, data any) (protocol.Envelope, error) {
	if t == protocol.TypeLogsUnsubscribe {
		g.calls <- call{t, id, data, nil}
		return protocol.Envelope{}, nil
	}
	c := call{t, id, data, make(chan answer, 1)}
	select {
	case g.calls <- c:
	case <-ctx.Done():
		return protocol.Envelope{}, ctx.Err()
	}
	select {
	case x := <-c.reply:
		return x.envelope, x.err
	case <-ctx.Done():
		return protocol.Envelope{}, ctx.Err()
	}
}
func fixture(t *testing.T) (*Module, *gateway) {
	t.Helper()
	g := &gateway{calls: make(chan call, 512)}
	m := New(Deps{Gateway: g, Instances: where{}})
	if err := m.WireGateway(); err != nil {
		t.Fatal(err)
	}
	return m, g
}
func take[T any](t *testing.T, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(3 * time.Second):
		t.Fatal("timed out")
		var zero T
		return zero
	}
}
func panelTestPos(i int) string { return fmt.Sprintf("%032x", i) }

func logFrame(t *testing.T, g *gateway, id, nodeID, text string) {
	t.Helper()
	e, err := protocol.NewEnvelope("msg", protocol.TypeLogChunk, "", protocol.LogChunk{SubscriptionID: id, PosEpoch: "position-epoch", Lines: []protocol.LogLine{{ID: "lg_1", Pos: panelTestPos(1), Text: text}}, Covered: &protocol.LogCoverage{Start: panelTestPos(1), End: panelTestPos(2)}})
	if err != nil {
		t.Fatal(err)
	}
	if err = g.chunk(t.Context(), nodeID, e); err != nil {
		t.Fatal(err)
	}
}
func TestSharedBarrierAndReconnect(t *testing.T) {
	m, g := fixture(t)
	a, b, c := make(chan realtime.LogNotice, 8), make(chan realtime.LogNotice, 8), make(chan realtime.LogNotice, 8)
	subscribe := func(q chan realtime.LogNotice) func() {
		t.Helper()
		stop, err := m.StreamLogs(t.Context(), "instance-one", func(n realtime.LogNotice) { q <- n })
		if err != nil {
			t.Fatal(err)
		}
		return stop
	}
	stopA, stopB := subscribe(a), subscribe(b)
	call1 := take(t, g.calls)
	if call1.t != protocol.TypeLogsSubscribe || call1.node != "node-one" {
		t.Fatal(call1)
	}
	id1 := call1.data.(protocol.LogsSubscribe).SubscriptionID
	logFrame(t, g, id1, "wrong-node", "spoofed")
	logFrame(t, g, id1, "node-one", "before callback scheduled") // wire result arrived; Call has not returned to its goroutine
	select {
	case <-a:
		t.Fatal("log before confirmation")
	default:
	}
	call1.reply <- answer{}
	for _, dest := range []chan realtime.LogNotice{a, b} {
		if !take(t, dest).Ready || !strings.Contains(string(take(t, dest).Chunk), "before callback scheduled") {
			t.Fatal("shared barrier")
		}
	}
	stopC := subscribe(c)
	logFrame(t, g, id1, "node-one", "late joiner")
	if !take(t, c).Ready || !strings.Contains(string(take(t, c).Chunk), "late joiner") {
		t.Fatal("late joiner dropped a row")
	}
	take(t, a)
	take(t, b)
	select {
	case x := <-g.calls:
		t.Fatalf("duplicate subscribe: %+v", x)
	default:
	}
	if err := g.connected(t.Context(), "node-one", protocol.Hello{}); err != nil {
		t.Fatal(err)
	}
	oldUnsub := take(t, g.calls)
	if oldUnsub.t != protocol.TypeLogsUnsubscribe || oldUnsub.data.(protocol.LogsUnsubscribe).SubscriptionID != id1 {
		t.Fatal(oldUnsub)
	}
	call2 := take(t, g.calls)
	id2 := call2.data.(protocol.LogsSubscribe).SubscriptionID
	if id1 == id2 {
		t.Fatal("reused device ID")
	}
	stopA()
	logFrame(t, g, id1, "node-one", "stale")
	stale := take(t, g.calls)
	if stale.t != protocol.TypeLogsUnsubscribe || stale.data.(protocol.LogsUnsubscribe).SubscriptionID != id1 {
		t.Fatal(stale)
	}
	logFrame(t, g, id1, "node-one", "stale again")
	logFrame(t, g, id2, "node-one", "new epoch")
	call2.reply <- answer{}
	for _, dest := range []chan realtime.LogNotice{b, c} {
		if !take(t, dest).Ready || !strings.Contains(string(take(t, dest).Chunk), "new epoch") {
			t.Fatal("reconnect barrier")
		}
	}
	select {
	case n := <-a:
		t.Fatalf("unsubscribed listener was called: %+v", n)
	default:
	}
	stopB()
	stopC()
	unsub := take(t, g.calls)
	if unsub.t != protocol.TypeLogsUnsubscribe || unsub.data.(protocol.LogsUnsubscribe).SubscriptionID != id2 {
		t.Fatal(unsub)
	}
}
func TestRetryableFailureAndUnwired(t *testing.T) {
	m, g := fixture(t)
	got := make(chan realtime.LogNotice, 2)
	stop, err := m.StreamLogs(t.Context(), "ins", func(n realtime.LogNotice) { got <- n })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	c := take(t, g.calls)
	c.reply <- answer{err: apierr.Conflict("node_offline", "internal endpoint")}
	err = take(t, got).Err
	if e := apierr.From(err); e.Code != "node_offline" || strings.Contains(e.Message, "internal endpoint") {
		t.Fatal(e)
	}
	c = take(t, g.calls)
	if c.t != protocol.TypeLogsUnsubscribe {
		t.Fatal(c)
	}
	if _, err = m.StreamLogs(t.Context(), "missing", func(realtime.LogNotice) {}); apierr.From(err).Status != 404 {
		t.Fatal(err)
	}
	if _, err = New(Deps{}).StreamLogs(t.Context(), "ins", func(realtime.LogNotice) {}); apierr.From(err).Status != 501 {
		t.Fatal(err)
	}
}
func TestHistoryWire(t *testing.T) {
	m, g := fixture(t)
	for _, path := range []string{"?limit=0", "?limit=1001", "?q=%ZZ", "?limit=2&limit=5", "?level=all"} {
		r := httptest.NewRequest("GET", "/instances/ins/logs"+path, nil)
		r.SetPathValue("id", "ins")
		if err := m.query(httptest.NewRecorder(), r); apierr.From(err).Status != 422 {
			t.Fatalf("%s: %v", path, err)
		}
	}
	r := httptest.NewRequest("GET", "/instances/ins/logs?limit=9&cursor=older&level=warn&q=a.b", nil)
	r.SetPathValue("id", "ins")
	w := httptest.NewRecorder()
	result := make(chan error, 1)
	go func() { result <- m.query(w, r) }()
	req := take(t, g.calls)
	want := protocol.LogsQuery{InstanceID: "ins", Limit: 9, Cursor: "older", Level: "warn", Contains: "a.b"}
	if req.t != protocol.TypeLogsQuery || req.node != "node-one" || req.data != want {
		t.Fatal(req)
	}
	e, err := protocol.NewEnvelope("msg", protocol.TypeResult, "cmd", protocol.LogsResult{PosEpoch: "position-epoch", Covered: &protocol.LogCoverage{Start: panelTestPos(1), End: panelTestPos(2)}, Lines: []protocol.LogLine{{ID: "ln", Pos: panelTestPos(1), Text: "example"}}})
	if err != nil {
		t.Fatal(err)
	}
	req.reply <- answer{envelope: e}
	if err := take(t, result); err != nil {
		t.Fatal(err)
	}
	var response struct {
		Lines    []publicLine          `json:"lines"`
		Next     any                   `json:"next_cursor"`
		PosEpoch string                `json:"pos_epoch"`
		Covered  *protocol.LogCoverage `json:"covered"`
	}
	if err = json.Unmarshal(w.Body.Bytes(), &response); err != nil || len(response.Lines) != 1 || response.Next != nil || response.PosEpoch != "position-epoch" || response.Lines[0].Pos != panelTestPos(1) || response.Covered == nil || response.Covered.Start != panelTestPos(1) || response.Covered.End != panelTestPos(2) || !strings.Contains(w.Body.String(), `"level":""`) || !strings.Contains(w.Body.String(), `"time":null`) {
		t.Fatalf("%s: %v", w.Body.String(), err)
	}
}

// Model 24 independent rate-limited devices while every subscribe result is
// stuck (the worst case for the shared pending buffers). Check both hard byte
// bounds and the actual Go heap retained after GC as more traffic arrives.
func TestPanelHeapUnderSustainedIngress(t *testing.T) {
	const devices = 24
	const linesPerChunk = 10
	const rounds = 16
	m, g := fixture(t)
	var stops []func()
	var calls []call
	var frames []protocol.Envelope
	for i := 0; i < devices; i++ {
		stop, err := m.StreamLogs(t.Context(), fmt.Sprintf("ins-%d", i), func(realtime.LogNotice) {})
		if err != nil {
			t.Fatal(err)
		}
		stops = append(stops, stop)
		c := take(t, g.calls)
		calls = append(calls, c)
		q := c.data.(protocol.LogsSubscribe)
		lines := make([]protocol.LogLine, linesPerChunk)
		for j := range lines {
			lines[j] = protocol.LogLine{ID: fmt.Sprintf("line-%d", j), Pos: panelTestPos(j), Level: "info", Text: strings.Repeat("a", 2048)}
		}
		e, err := protocol.NewEnvelope("msg", protocol.TypeLogChunk, "", protocol.LogChunk{SubscriptionID: q.SubscriptionID, PosEpoch: "position-epoch", Lines: lines})
		if err != nil {
			t.Fatal(err)
		}
		frames = append(frames, e)
	}
	defer func() {
		for i, stop := range stops {
			stop()
			calls[i].reply <- answer{}
		}
		for range stops {
			take(t, g.calls)
		}
	}()
	heap := func() uint64 {
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		return stats.HeapAlloc
	}
	baseline := heap()
	begin := time.Now()
	// 240 rows every 100 ms = 2,400 rows per second through validation + decoding.
	tok := time.NewTicker(100 * time.Millisecond)
	defer tok.Stop()
	var samples []uint64
	for i := 0; i < rounds; i++ {
		<-tok.C
		for _, e := range frames {
			if err := g.chunk(t.Context(), "node-one", e); err != nil {
				t.Fatal(err)
			}
		}
		switch i {
		case 3, 7, 11, 15:
			samples = append(samples, heap())
		}
	}
	elapsed := time.Since(begin)
	m.mu.Lock()
	total := 0
	var dropped int
	for _, s := range m.active {
		if len(s.pending) > maxPendingChunks || s.pendingBytes > maxPendingBytes {
			t.Error("pending exceeded hard limit")
		}
		total += s.pendingBytes
		dropped += s.lost
	}
	m.mu.Unlock()
	t.Logf("%d rows, %.0f rows/s, base heap %d bytes, heap at 0.4/0.8/1.2/1.6s %v bytes, pending %d bytes, dropped %d", devices*rounds*linesPerChunk, float64(devices*rounds*linesPerChunk)/elapsed.Seconds(), baseline, samples, total, dropped)
	if dropped == 0 || samples[3] > baseline+devices*maxPendingBytes+(2<<20) || samples[3] > samples[2]+(1<<20) {
		t.Fatal("pending queue did not plateau")
	}
}

func TestReconnectDuringSubscribeAndEnded(t *testing.T) {
	m, g := fixture(t)
	notices := make(chan realtime.LogNotice, 8)
	stop, err := m.StreamLogs(t.Context(), "ins", func(n realtime.LogNotice) { notices <- n })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	old := take(t, g.calls)
	if err = g.connected(t.Context(), "node-one", protocol.Hello{}); err != nil {
		t.Fatal(err)
	}
	old.reply <- answer{}
	unsub := take(t, g.calls)
	if unsub.t != protocol.TypeLogsUnsubscribe || unsub.data.(protocol.LogsUnsubscribe).SubscriptionID != old.data.(protocol.LogsSubscribe).SubscriptionID {
		t.Fatal(unsub)
	}
	sub := take(t, g.calls)
	sub.reply <- answer{}
	if !take(t, notices).Ready {
		t.Fatal("new subscription not ready")
	}
	ended := protocol.LogsEnded{SubscriptionID: sub.data.(protocol.LogsSubscribe).SubscriptionID, Code: protocol.LogsReadFailed}
	e, err := protocol.NewEnvelope("ended", protocol.TypeLogsEnded, "", ended)
	if err != nil {
		t.Fatal(err)
	}
	if err = g.ended(t.Context(), "other-node", e); err != nil {
		t.Fatal(err)
	}
	select {
	case n := <-notices:
		t.Fatal(n)
	default:
	}
	if err = g.ended(t.Context(), "node-one", e); err != nil {
		t.Fatal(err)
	}
	if got := apierr.From(take(t, notices).Err); got.Code != protocol.LogsReadFailed {
		t.Fatal(got)
	}
}

func TestHistoryCancelAndPerInstanceAdmission(t *testing.T) {
	m, g := fixture(t)
	request := func(ctx context.Context, id string) *http.Request {
		r := httptest.NewRequest("GET", "/instances/"+id+"/logs", nil).WithContext(ctx)
		r.SetPathValue("id", id)
		return r
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.query(httptest.NewRecorder(), request(ctx, "first")) }()
	take(t, g.calls) // first instance's query remains outstanding
	if err := m.query(httptest.NewRecorder(), request(t.Context(), "first")); apierr.From(err).Status != 429 {
		t.Fatal(err)
	}
	second := make(chan error, 1)
	w := httptest.NewRecorder()
	go func() { second <- m.query(w, request(t.Context(), "second")) }()
	other := take(t, g.calls)
	if other.data.(protocol.LogsQuery).InstanceID != "second" {
		t.Fatal(other)
	}
	e, err := protocol.NewEnvelope("msg", protocol.TypeResult, "cmd", protocol.LogsResult{Lines: []protocol.LogLine{}, NextCursor: "older", PosEpoch: "position-epoch"})
	if err != nil {
		t.Fatal(err)
	}
	other.reply <- answer{envelope: e}
	if err = take(t, second); err != nil || !strings.Contains(w.Body.String(), `"next_cursor":"older"`) || !strings.Contains(w.Body.String(), `"lines":[]`) {
		t.Fatal(err, w.Body.String())
	}
	cancel()
	// Do not wait for the cancelled request's goroutine to release its slot.
	// A replacement request should get the slot even if it has to queue.
	replacement := make(chan error, 1)
	go func() { replacement <- m.query(httptest.NewRecorder(), request(t.Context(), "first")) }()
	r := take(t, g.calls)
	if r.data.(protocol.LogsQuery).InstanceID != "first" {
		t.Fatal(r)
	}
	r.reply <- answer{envelope: e}
	if err = take(t, replacement); err != nil {
		t.Fatal(err)
	}
	if err = take(t, done); err == nil {
		t.Fatal("cancellation did not reach gateway call")
	}
}

func TestHistoryQueueWaitsAndHonorsRequestCancellation(t *testing.T) {
	m, _ := fixture(t)
	release, err := m.acquireQuery(t.Context(), "instance")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	queued := make(chan error, 1)
	go func() {
		r, err := m.acquireQuery(ctx, "instance")
		if r != nil {
			r()
		}
		queued <- err
	}()
	limit := time.Now().Add(time.Second)
	for len(m.historyWait) == 0 && time.Now().Before(limit) {
		select {
		case err := <-queued:
			t.Fatalf("did not wait: %v", err)
		default:
		}
		time.Sleep(time.Millisecond)
	}
	if len(m.historyWait) != 1 {
		t.Fatal("did not observe queued query")
	}
	cancel()
	if err := take(t, queued); err != context.Canceled {
		t.Fatal(err)
	}
	if len(m.historyWait) != 0 {
		t.Fatal("waiting slot leaked")
	}
	release()
}

func TestBufferedCoverageLossAndReconnect(t *testing.T) {
	m, g := fixture(t)
	a, b := make(chan realtime.LogNotice, 64), make(chan realtime.LogNotice, 64)
	for _, dst := range []chan realtime.LogNotice{a, b} {
		stop, err := m.StreamLogs(t.Context(), "shared", func(n realtime.LogNotice) { dst <- n })
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
	}
	sub := take(t, g.calls)
	id := sub.data.(protocol.LogsSubscribe).SubscriptionID
	sendChunk := func(epoch string, start, dropped int) {
		t.Helper()
		p := protocol.LogChunk{SubscriptionID: id, PosEpoch: epoch, Lines: []protocol.LogLine{{ID: fmt.Sprint(start), Pos: panelTestPos(start), Text: "line"}}, Covered: &protocol.LogCoverage{Start: panelTestPos(start), End: panelTestPos(start + 1)}, Dropped: dropped}
		e, err := protocol.NewEnvelope("chunk", protocol.TypeLogChunk, "", p)
		if err != nil {
			t.Fatal(err)
		}
		if err = g.chunk(t.Context(), "node-one", e); err != nil {
			t.Fatal(err)
		}
	}
	get := func(c chan realtime.LogNotice) publicChunk {
		t.Helper()
		n := take(t, c)
		var p publicChunk
		if err := json.Unmarshal(n.Chunk, &p); err != nil {
			t.Fatal(err, n)
		}
		return p
	}
	for i := 0; i < maxPendingChunks; i++ {
		sendChunk("first", i, 0)
	}
	sendChunk("next", 0, 0) // cannot buffer this new epoch's first row
	sub.reply <- answer{}
	for _, dst := range []chan realtime.LogNotice{a, b} {
		if !take(t, dst).Ready {
			t.Fatal("no subscription confirmation")
		}
		for i := 0; i < maxPendingChunks; i++ {
			p := get(dst)
			if p.PosEpoch != "first" || p.Covered == nil || p.Covered.Start != panelTestPos(i) || p.Covered.End != panelTestPos(i+1) || p.Lines[0].Pos != panelTestPos(i) {
				t.Fatal(p)
			}
		}
		p := get(dst)
		if p.PosEpoch != "next" || p.Covered != nil || p.Dropped != 1 || len(p.Lines) != 0 {
			t.Fatal(p)
		}
	}
	sendChunk("next", 1, 3)
	sendChunk("next", 2, 0)
	for _, dst := range []chan realtime.LogNotice{a, b} {
		if p := get(dst); p.Covered != nil || p.Dropped != 3 {
			t.Fatal(p)
		}
		if p := get(dst); p.PosEpoch != "next" || p.Covered == nil || p.Covered.Start != panelTestPos(2) {
			t.Fatal(p)
		}
	}
	if err := g.connected(t.Context(), "node-one", protocol.Hello{}); err != nil {
		t.Fatal(err)
	}
	take(t, g.calls) // retire previous subscription
	sub = take(t, g.calls)
	id = sub.data.(protocol.LogsSubscribe).SubscriptionID
	sub.reply <- answer{}
	for _, dst := range []chan realtime.LogNotice{a, b} {
		if !take(t, dst).Ready {
			t.Fatal("no reconnect confirmation")
		}
	}
	sendChunk("restarted", 1, 0)
	for _, dst := range []chan realtime.LogNotice{a, b} {
		if p := get(dst); p.PosEpoch != "restarted" || p.Covered == nil {
			t.Fatal(p)
		}
	}
}

func TestLogSecretsUnavailableTerminatesWithSafeReason(t *testing.T) {
	m, g := fixture(t)
	notices := make(chan realtime.LogNotice, 2)
	stop, err := m.StreamLogs(t.Context(), "ins", func(n realtime.LogNotice) { notices <- n })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	sub := take(t, g.calls)
	sub.reply <- answer{}
	if !take(t, notices).Ready {
		t.Fatal("subscription not ready")
	}
	ended := protocol.LogsEnded{SubscriptionID: sub.data.(protocol.LogsSubscribe).SubscriptionID, Code: protocol.LogsReadFailed, Reason: protocol.ErrLogSecretsUnavailable}
	e, err := protocol.NewEnvelope("ended", protocol.TypeLogsEnded, "", ended)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.ended(t.Context(), "node-one", e); err != nil {
		t.Fatal(err)
	}
	if got := apierr.From(take(t, notices).Err); got.Code != string(protocol.ErrLogSecretsUnavailable) || !strings.Contains(got.Message, "历史日志凭据") {
		t.Fatal(got)
	}
}
