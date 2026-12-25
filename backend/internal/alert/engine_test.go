package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

func fixture(t *testing.T) *Module {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	b, err := secret.NewBox(bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return New(Deps{DB: db, Secrets: b, Bus: events.NewBus()})
}
func call(t *testing.T, h func(http.ResponseWriter, *http.Request) error, key, input string, want int) string {
	t.Helper()
	r := httptest.NewRequest("POST", "/", strings.NewReader(input))
	r.SetPathValue("id", key)
	w := httptest.NewRecorder()
	if err := h(w, r); err != nil {
		t.Fatal(err)
	}
	if w.Code != want {
		t.Fatalf("status %d want %d", w.Code, want)
	}
	return w.Body.String()
}
func create(t *testing.T, h func(http.ResponseWriter, *http.Request) error, input string) (string, string) {
	t.Helper()
	body := call(t, h, "", input, 201)
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil || out.ID == "" {
		t.Fatal("response has no ID", err)
	}
	return out.ID, body
}
func exec(t *testing.T, m *Module, stmt string, args ...any) {
	t.Helper()
	if _, err := m.DB.ExecContext(t.Context(), stmt, args...); err != nil {
		t.Fatal(err)
	}
}
func count(t *testing.T, m *Module, stmt string, want int) {
	t.Helper()
	var got int
	if err := m.DB.QueryRowContext(t.Context(), stmt).Scan(&got); err != nil || got != want {
		t.Fatalf("%s: count %d want %d: %v", stmt, got, want, err)
	}
}

type fakeNodes struct{ now []node.Node }

func (f *fakeNodes) Get(context.Context, string) (node.Node, error) { return node.Node{}, nil }
func (f *fakeNodes) List(context.Context) ([]node.Node, error)      { return f.now, nil }
func TestDebounceRecoveryRestart(t *testing.T) {
	m := fixture(t)
	c, body := create(t, m.createChannel, `{"type":"webhook","name":"test","webhook":{"url":"https://example.com/private?token=needle","signing_secret":"hook-secret"}}`)
	if strings.Contains(body, "needle") || strings.Contains(body, "hook-secret") || !strings.Contains(body, "example.com") {
		t.Fatal("unsafe webhook projection")
	}
	var sealed []byte
	if err := m.DB.QueryRowContext(t.Context(), `SELECT config_enc FROM alert_channels`).Scan(&sealed); err != nil || bytes.Contains(sealed, []byte("hook-secret")) {
		t.Fatal("config storage", err)
	}
	call(t, m.updateChannel, c, `{"name":"renamed","webhook":{}}`, 200)
	stored, err := m.getChannel(t.Context(), m.DB, c)
	if err != nil || stored.config.Webhook.SigningSecret != "hook-secret" {
		t.Fatal("patch discarded secret", err)
	}
	create(t, m.createRule, `{"type":"node_offline","name":"off","channel_ids":["`+c+`"],"for_seconds":10,"cooldown_seconds":0}`)
	base := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
	f := &fakeNodes{[]node.Node{{ID: "nod_1", Name: "edge", Online: false}}}
	m.Nodes = f
	evaluate := func(offset int, online bool) {
		t.Helper()
		f.now[0].Online = online
		if err := m.reconcile(t.Context(), base.Add(time.Duration(offset)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	evaluate(0, false)
	evaluate(5, true)
	evaluate(6, false)
	evaluate(12, false)
	count(t, m, `SELECT count(*) FROM alert_events`, 0)
	m = New(m.Deps) // fresh module, no in-memory rule state
	evaluate(16, false)
	evaluate(17, false)
	count(t, m, `SELECT count(*) FROM alert_events WHERE status='firing'`, 1)
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE kind='firing'`, 1)
	evaluate(20, true)
	evaluate(21, true)
	count(t, m, `SELECT count(*) FROM alert_events WHERE status='resolved'`, 1)
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE kind='resolved'`, 1)
	if v := call(t, m.listEvents, "", "", 200); !strings.Contains(v, `"target_name":"edge"`) || !strings.Contains(v, `"channel_name":"renamed"`) {
		t.Fatal("history lacks labels")
	}
}
func TestLoginPolicyAndPointSignals(t *testing.T) {
	m := fixture(t)
	create(t, m.createRule, `{"type":"login_failed","name":"logins","channel_ids":[],"params":{"failure_count":5}}`)
	create(t, m.createRule, `{"type":"upgrade_failed","name":"upgrades","channel_ids":[]}`)
	now := time.Now().Truncate(time.Millisecond)
	ctx := t.Context()
	record := func(e events.Event) {
		t.Helper()
		if err := m.recordSignal(ctx, e, now); err != nil {
			t.Fatal(err)
		}
	}
	check := func(at time.Time) {
		t.Helper()
		if err := m.reconcile(ctx, at); err != nil {
			t.Fatal(err)
		}
	}
	record(events.Event{Topic: events.LoginFailed, At: now.Add(-10 * time.Minute)})
	for i := 0; i < 4; i++ {
		record(events.Event{Topic: events.LoginFailed, At: now.Add(-time.Minute)})
	}
	check(now)
	count(t, m, `SELECT count(*) FROM alert_events`, 0)
	record(events.Event{Topic: events.LoginFailed, At: now})
	record(events.Event{Topic: events.UpgradeChanged, EntityID: "job_1", At: now, Data: map[string]any{"status": "failed", "error": "provider secret"}})
	check(now)
	count(t, m, `SELECT count(*) FROM alert_events WHERE status='firing'`, 2)
	record(events.Event{Topic: events.UpgradeChanged, EntityID: "job_1", At: now, Data: map[string]any{"status": "succeeded"}})
	record(events.Event{Topic: events.UpgradeChanged, EntityID: "job_1", At: now.Add(-time.Second), Data: map[string]any{"status": "failed"}})
	check(now.Add(time.Minute * 10))
	count(t, m, `SELECT count(*) FROM alert_events WHERE status='resolved'`, 2)
	count(t, m, `SELECT count(*) FROM alert_events WHERE message LIKE '%secret%'`, 0)
}
