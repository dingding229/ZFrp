package realtime

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

func TestS1SessionLifecycle(t *testing.T) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err = db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	box, err := secret.NewBox(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	bus := events.NewBus()
	a := auth.New(auth.Deps{Log: log, DB: db, Secrets: box, SetupToken: "setup-token-for-tests", Bus: bus})
	m := New(Deps{Sessions: a, Bus: bus}) // production 30s periodic checker is too slow to satisfy this test
	a.SessionsRevoked = m.RevokeSessions
	h, err := httpapi.New(httpapi.Options{Log: log, AdminAuth: a, AgentAuth: &authFake{}, Ready: db.PingContext, Modules: []httpapi.Module{a, m}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	call := func(t *testing.T, method, path, body string, cookie *http.Cookie, status int) *http.Response {
		t.Helper()
		r, err := http.NewRequestWithContext(t.Context(), method, srv.URL+httpapi.Prefix+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Origin", srv.URL)
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		p, err := srv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		p.Body.Close()
		if p.StatusCode != status {
			t.Fatalf("%s %s: status=%d; want %d", method, path, p.StatusCode, status)
		}
		return p
	}
	first := call(t, "POST", "/auth/setup", `{"setup_token":"setup-token-for-tests","username":"owner","password":"fictional long password"}`, nil, 201)
	owner := first.Cookies()[0]
	login := `{"username":"owner","password":"fictional long password"}`
	ownerWS, _, err := dial(t, srv, http.Header{"Origin": {srv.URL}, "Cookie": {owner.Name + "=" + owner.Value}}, "")
	if err != nil || readMessage(t, ownerWS).Type != "ready" {
		t.Fatalf("owner websocket not ready: %v", err)
	}
	for _, mode := range []string{"logout", "revoke", "revoke_others", "password"} {
		t.Run(mode, func(t *testing.T) {
			c := call(t, "POST", "/auth/login", login, nil, 200).Cookies()[0]
			header := http.Header{"Origin": {srv.URL}, "Cookie": {c.Name + "=" + c.Value}}
			ws, _, err := dial(t, srv, header, "")
			if err != nil {
				t.Fatal(err)
			}
			if readMessage(t, ws).Type != "ready" {
				t.Fatal("missing ready")
			}
			req := httptest.NewRequest("GET", srv.URL+httpapi.Prefix+"/ws", nil)
			req.AddCookie(c)
			principal, err := a.AuthenticateAdmin(req.WithContext(t.Context()))
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "logout":
				call(t, "POST", "/auth/logout", "", c, 204)
			case "revoke":
				call(t, "DELETE", "/auth/sessions/"+principal.SessionID, "", owner, 204)
			case "revoke_others":
				call(t, "DELETE", "/auth/sessions", "", owner, 204)
			case "password":
				call(t, "POST", "/auth/password", `{"current_password":"fictional long password","new_password":"another fictional password"}`, owner, 204)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if _, _, err = ws.Read(ctx); websocket.CloseStatus(err) != 4401 {
				t.Fatalf("%s did not close with 4401: %v", mode, err)
			}
			// Only this session is revoked, and the surviving connection sees no
			// internal message before its next solicited reply.
			sendRequest(t, ownerWS, request{Type: "subscribe", Topics: []string{"not-a-topic"}, RequestID: mode})
			if msg := readMessage(t, ownerWS); msg.Type != "error" || msg.RequestID != mode {
				t.Fatalf("surviving session received unexpected message: %+v", msg)
			}
		})
	}
	call(t, "GET", "/auth/me", "", owner, 200) // password change preserves initiating session per contract
}
