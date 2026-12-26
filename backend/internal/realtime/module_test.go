package realtime

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
)

type authFake struct {
	valid  atomic.Bool
	expiry atomic.Int64
	checks atomic.Int64
}

func (a *authFake) AuthenticateAdmin(r *http.Request) (httpapi.Principal, error) {
	if c, err := r.Cookie("sid"); err != nil || c.Value != "one" {
		return httpapi.Principal{}, apierr.Unauthorized()
	}
	ok, _ := a.SessionValid(r.Context(), "session-one")
	if !ok {
		return httpapi.Principal{}, apierr.Unauthorized()
	}
	return httpapi.Principal{SessionID: "session-one"}, nil
}
func (a *authFake) AuthenticateAgent(*http.Request) (httpapi.Principal, error) {
	return httpapi.Principal{}, apierr.Unauthorized()
}
func (a *authFake) SessionValid(_ context.Context, sid string) (bool, error) {
	a.checks.Add(1)
	exp := a.expiry.Load()
	return sid == "session-one" && a.valid.Load() && (exp == 0 || time.Now().UnixNano() < exp), nil
}
func server(t *testing.T, d Deps, interval time.Duration) (*httptest.Server, *authFake) {
	t.Helper()
	a := &authFake{}
	a.valid.Store(true)
	d.Sessions = a
	m := New(d)
	if interval > 0 {
		m.interval = interval
	}
	h, err := httpapi.New(httpapi.Options{Log: slog.New(slog.DiscardHandler), AdminAuth: a, AgentAuth: a, PublicURL: d.PublicURL, Ready: func(context.Context) error { return nil }, Modules: []httpapi.Module{m}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, a
}
func dial(t *testing.T, srv *httptest.Server, h http.Header, host string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	c, r, e := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/api/v1/ws", &websocket.DialOptions{HTTPHeader: h, Host: host})
	if c != nil {
		t.Cleanup(func() { c.CloseNow() })
	}
	if e != nil && r != nil && r.Body != nil {
		r.Body.Close()
	}
	return c, r, e
}
func header(origin string) http.Header { return http.Header{"Origin": {origin}, "Cookie": {"sid=one"}} }
func readMessage(t *testing.T, c *websocket.Conn) message {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_, p, err := c.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var m message
	if err := json.Unmarshal(p, &m); err != nil {
		t.Fatal(err)
	}
	return m
}
func sendRequest(t *testing.T, c *websocket.Conn, v request) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err = c.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
}
func TestOriginBeforeUpgrade(t *testing.T) {
	pub, _ := url.Parse("https://panel.example:7443")
	srv, _ := server(t, Deps{PublicURL: pub}, 0)
	cases := []struct {
		name, origin, host, fetch string
		extra, anonymous          bool
		want                      int
	}{
		{name: "missing", want: 403},
		{name: "null", origin: "null", want: 403},
		{name: "two", origin: pub.String(), extra: true, want: 403},
		{name: "siblings", origin: "https://sibling.example:7443", want: 403},
		{name: "scheme", origin: "http://panel.example:7443", want: 403},
		{name: "port", origin: "https://panel.example:8443", want: 403},
		{name: "forged host and origin", origin: "https://attacker.example", host: "attacker.example", want: 403},
		{name: "fetch site", origin: pub.String(), fetch: "same-site", want: 403},
		{name: "empty fetch site", origin: pub.String(), fetch: "empty-header", want: 403},
		{name: "proxy rewrites host", origin: pub.String(), host: "upstream.internal", fetch: "same-origin", want: 101},
		{name: "not logged in", origin: pub.String(), anonymous: true, want: 401},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := header(tc.origin)
			if tc.origin == "" {
				h.Del("Origin")
			}
			if tc.extra {
				h.Add("Origin", pub.String())
			}
			if tc.fetch != "" {
				h.Set("Sec-Fetch-Site", tc.fetch)
			}
			if tc.fetch == "empty-header" {
				h.Set("Sec-Fetch-Site", "")
			}
			if tc.anonymous {
				h.Del("Cookie")
			}
			c, r, err := dial(t, srv, h, tc.host)
			if r == nil || r.StatusCode != tc.want {
				t.Fatalf("conn=%v resp=%v err=%v", c, r, err)
			}
			if tc.want == 101 {
				if c == nil || readMessage(t, c).Type != "ready" {
					t.Fatal("missing ready")
				}
			} else if c != nil {
				t.Fatal("forbidden request upgraded")
			}
		})
	}
	direct, _ := server(t, Deps{}, 0)
	t.Run("direct", func(t *testing.T) {
		c, _, err := dial(t, direct, header(direct.URL), "")
		if err != nil || readMessage(t, c).Type != "ready" {
			t.Fatal(err)
		}
	})
	t.Run("direct port mismatch", func(t *testing.T) {
		_, r, err := dial(t, direct, header("http://127.0.0.1:1"), "")
		if err == nil || r == nil || r.StatusCode != 403 {
			t.Fatalf("%v: %v", r, err)
		}
	})
}

func TestSessionInvalidatedWithoutBus(t *testing.T) {
	for _, mode := range []string{"logout", "revoke", "password change", "expire"} {
		t.Run(mode, func(t *testing.T) {
			srv, a := server(t, Deps{}, 20*time.Millisecond)
			c, _, err := dial(t, srv, header(srv.URL), "")
			if err != nil {
				t.Fatal(err)
			}
			if readMessage(t, c).Type != "ready" {
				t.Fatal("missing ready")
			}
			before := a.checks.Load()
			if mode == "expire" {
				a.expiry.Store(time.Now().Add(25 * time.Millisecond).UnixNano())
			} else {
				a.valid.Store(false)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if _, _, err = c.Read(ctx); websocket.CloseStatus(err) != 4401 || a.checks.Load() <= before {
				t.Fatalf("expected 4401 after recheck, got %v", err)
			}
		})
	}
}

type logFake func(context.Context, string, func(LogNotice)) (func(), error)

func (f logFake) StreamLogs(ctx context.Context, id string, cb func(LogNotice)) (func(), error) {
	return f(ctx, id, cb)
}
func TestValidationAndAcknowledgement(t *testing.T) {
	in := make(chan func(LogNotice), 2)
	stopped := make(chan struct{}, 2)
	bus := events.NewBus()
	d := Deps{Bus: bus, Logs: logFake(func(_ context.Context, id string, notify func(LogNotice)) (func(), error) {
		if id != "ins_ok" {
			return nil, apierr.NotFound("实例")
		}
		in <- notify
		return func() { stopped <- struct{}{} }, nil
	})}
	srv, _ := server(t, d, 0)
	c, _, err := dial(t, srv, header(srv.URL), "")
	if err != nil {
		t.Fatal(err)
	}
	readMessage(t, c)
	sendRequest(t, c, request{Type: "subscribe", Topics: []string{"logs:ins_ok", "logs:ins_other", "auth.login_failed"}})
	for i := 0; i < 3; i++ {
		m := readMessage(t, c)
		if m.Type != "error" || m.Topic == "" || m.Error.Code != "validation_failed" || m.RequestID != "" {
			t.Fatal(m)
		}
	}
	sendRequest(t, c, request{Type: "subscribe", Topics: []string{"logs:ins_other"}, RequestID: "bad"})
	if m := readMessage(t, c); m.Type != "error" || m.Topic != "logs:ins_other" || m.RequestID != "bad" || m.Error.Code != "not_found" {
		t.Fatal(m)
	}
	sendRequest(t, c, request{Type: "subscribe", Topics: []string{"logs:ins_ok", "node.changed"}, RequestID: "first"})
	cb := <-in
	cb(LogNotice{Ready: true})
	cb(LogNotice{Chunk: json.RawMessage(`{"lines":[],"dropped":1}`)})
	if m := readMessage(t, c); m.Type != "subscribed" || m.Topic != "logs:ins_ok" || m.RequestID != "first" {
		t.Fatal(m)
	}
	if m := readMessage(t, c); m.Type != "event" || m.Topic != "logs:ins_ok" {
		t.Fatal(m)
	}
	cb(LogNotice{Ready: true})
	if m := readMessage(t, c); m.Type != "subscribed" || m.RequestID != "first" {
		t.Fatal(m)
	}
	sendRequest(t, c, request{Type: "unsubscribe", Topics: []string{"logs:ins_ok"}})
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("unsubscribe not delivered")
	}
	cb(LogNotice{Ready: true})
	bus.Publish(events.NodeChanged, "node-one", map[string]string{"token": "never forward"})
	if m := readMessage(t, c); m.Type != "event" || m.Topic != "node.changed" || m.EntityID != "node-one" || len(m.Data) > 0 {
		t.Fatal(m)
	}
}

func TestLimits(t *testing.T) {
	srv, _ := server(t, Deps{}, 0)
	for i := 0; i < maxSessionConnections; i++ {
		c, _, e := dial(t, srv, header(srv.URL), "")
		if e != nil || readMessage(t, c).Type != "ready" {
			t.Fatal(e)
		}
	}
	if _, r, e := dial(t, srv, header(srv.URL), ""); e == nil || r == nil || r.StatusCode != 429 {
		t.Fatalf("%v: %v", r, e)
	}
	m := New(Deps{})
	for i := 0; i < maxSessionConnections; i++ {
		if !m.acquire("s") {
			t.Fatal(i)
		}
	}
	if !m.changeTopics("s", maxSessionTopics) || m.changeTopics("s", 1) || !m.changeTopics("s", -1) || !m.changeTopics("s", 1) {
		t.Fatal("session topic quota")
	}
	cl := &client{out: make(chan outgoing, queueLength), slow: make(chan struct{}, 1)}
	for i := 0; i < 1000; i++ {
		cl.send(message{Type: "event"}, nil)
	}
	if len(cl.out) != queueLength || len(cl.slow) != 1 {
		t.Fatal("outbound queue not bounded")
	}
}

func TestSlowSocketIsClosedAndSubscriptionStopped(t *testing.T) {
	callbacks := make(chan func(LogNotice), 1)
	stopped := make(chan struct{}, 1)
	srv, _ := server(t, Deps{Logs: logFake(func(_ context.Context, _ string, cb func(LogNotice)) (func(), error) {
		callbacks <- cb
		return func() { stopped <- struct{}{} }, nil
	})}, 0)
	c, _, err := dial(t, srv, header(srv.URL), "")
	if err != nil {
		t.Fatal(err)
	}
	readMessage(t, c)
	sendRequest(t, c, request{Type: "subscribe", Topics: []string{"logs:ins_ok"}, RequestID: "r"})
	var cb func(LogNotice)
	select {
	case cb = <-callbacks:
	case <-time.After(2 * time.Second):
		t.Fatal("no subscription")
	}
	cb(LogNotice{Ready: true})
	if readMessage(t, c).Type != "subscribed" {
		t.Fatal("missing acknowledgement")
	}
	// Stop consuming after the ack. A frame is under the per-frame bound, but
	// enough cannot fit in the bounded queue and the loopback TCP send buffer.
	frame := json.RawMessage(`{"lines":[{"text":"` + strings.Repeat("x", 200<<10) + `"}],"dropped":0}`)
	for i := 0; i < 128; i++ {
		cb(LogNotice{Chunk: frame})
	}
	c.SetReadLimit(300 << 10)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for {
		if _, _, err = c.Read(ctx); err != nil {
			break
		}
	}
	if websocket.CloseStatus(err) != websocket.StatusTryAgainLater {
		t.Fatalf("slow socket did not close with 1013: %v", err)
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("device stream not stopped after socket closed")
	}
}

func TestReadLimit(t *testing.T) {
	srv, _ := server(t, Deps{}, 0)
	c, _, err := dial(t, srv, header(srv.URL), "")
	if err != nil {
		t.Fatal(err)
	}
	readMessage(t, c)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err = c.Write(ctx, websocket.MessageText, []byte(strings.Repeat("x", maxMessage+1))); err != nil {
		t.Fatal(err)
	}
	if _, _, err = c.Read(ctx); websocket.CloseStatus(err) != websocket.StatusMessageTooBig {
		t.Fatalf("oversized frame not rejected: %v", err)
	}
}

func TestLogQueueReservesControlFramesAndBytes(t *testing.T) {
	m := New(Deps{})
	c := &client{module: m, out: make(chan outgoing, outboundLength), slow: make(chan struct{}, 1)}
	for i := 0; i < queueLength; i++ {
		c.send(message{Type: "event", Data: []byte("{}")}, nil)
	}
	for i := 0; i < maxTopics; i++ {
		c.send(errorMessage("logs:ins", "req", apierr.Validation()), nil)
	}
	if len(c.out) != outboundLength || len(c.slow) != 0 {
		t.Fatalf("no room for a valid control burst: %d", len(c.out))
	}
	for len(c.out) > 0 {
		c.release(<-c.out)
	}
	if c.queued.Load() != 0 || m.queued.Load() != 0 {
		t.Fatal("queue reservation leaked")
	}
	for i := 0; i <= clientQueueBytes/maxChunk; i++ {
		c.send(message{Type: "event", Data: make([]byte, maxChunk)}, nil)
	}
	if c.queued.Load() != clientQueueBytes || len(c.slow) != 1 {
		t.Fatal("byte limit was not enforced")
	}
	for len(c.out) > 0 {
		c.release(<-c.out)
	}
	// Reserve capacity on behalf of other clients and check global rejection
	// rolls back this client's reservation.
	m.queued.Store(globalQueueBytes)
	c.send(message{Type: "event", Data: []byte("{}")}, nil)
	if c.queued.Load() != 0 || c.chunks.Load() != 0 || len(c.out) != 0 || m.queued.Load() != globalQueueBytes {
		t.Fatal("global byte limit was not enforced")
	}
}
