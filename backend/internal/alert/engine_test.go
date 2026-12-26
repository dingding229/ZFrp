package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/settings"
	"github.com/dingding229/ZFrp/backend/internal/stats"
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
	j, err := m.claimAt(t.Context(), base.Add(21*time.Second))
	if err != nil || j.key == "" {
		t.Fatal("claim firing", err)
	}
	if err := m.finish(t.Context(), j, base.Add(21*time.Second), nil); err != nil {
		t.Fatal(err)
	}
	evaluate(22, true)
	evaluate(23, true)
	count(t, m, `SELECT count(*) FROM alert_events WHERE status='resolved'`, 1)
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE kind='resolved'`, 1)
	if v := call(t, m.listEvents, "", "", 200); !strings.Contains(v, `"target_name":"edge"`) || !strings.Contains(v, `"channel_name":"renamed"`) {
		t.Fatal("history lacks labels")
	}
}
func TestLoginPolicyAndPointSignals(t *testing.T) {
	m := fixture(t)
	create(t, m.createRule, `{"type":"login_failed","name":"logins","channel_ids":[],"params":{"failure_count":5}}`)
	create(t, m.createRule, `{"type":"deploy_failed","name":"deployments","channel_ids":[]}`)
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
	deployments := []DeploymentRef{{InstanceID: "ins_1", Name: "edge", State: "failed", At: now}}
	m.Deployments = func(context.Context) ([]DeploymentRef, error) { return deployments, nil }
	check(now)
	count(t, m, `SELECT count(*) FROM alert_events WHERE status='firing'`, 2)
	deployments[0].State = "pending"
	check(now.Add(time.Second))
	count(t, m, `SELECT count(*) FROM alert_events WHERE rule_type='deploy_failed' AND status='firing'`, 1)
	deployments = nil // deleted instance; no revision event or synthetic success

	check(now.Add(time.Minute * 10))
	count(t, m, `SELECT count(*) FROM alert_events WHERE status='resolved'`, 2)
	count(t, m, `SELECT count(*) FROM alert_events WHERE message LIKE '%secret%'`, 0)
}

func TestOrphanAndOutcomesReconcileWithoutEvents(t *testing.T) {
	m := fixture(t)
	create(t, m.createRule, `{"type":"instance_down","name":"orphan","channel_ids":[]}`)
	create(t, m.createRule, `{"type":"upgrade_failed","name":"upgrade","channel_ids":[]}`)
	create(t, m.createRule, `{"type":"backup_failed","name":"backup","channel_ids":[]}`)
	now := time.Now().Truncate(time.Millisecond)
	orphans := []OrphanRef{{NodeID: "nod_a", InstanceID: "ins_1"}, {NodeID: "nod_b", InstanceID: "ins_1"}}
	backups := []Outcome{{ID: "bak_old", Status: "failed", FinishedAt: now.Add(-time.Hour)}, {ID: "bak_bad", Status: "failed", FinishedAt: now.Add(time.Second)}}
	upgrades := []Outcome{{ID: "job_partial", InstanceID: "ins_2", Status: "rolled_back", FinishedAt: now.Add(time.Second)}, {ID: "job_partial", InstanceID: "ins_3", Status: "succeeded", FinishedAt: now.Add(time.Second)}}
	m.Orphans = func(context.Context) ([]OrphanRef, error) { return orphans, nil }
	m.Backups = func(context.Context) ([]Outcome, error) { return backups, nil }
	m.Upgrades = func(context.Context) ([]Outcome, error) { return upgrades, nil }
	m.Instances = &fakeInstanceList{rows: []instance.Instance{{ID: "ins_2"}, {ID: "ins_3"}}}
	m.Bus = nil // There is no event delivery or memory of previous producers.
	if err := m.reconcile(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	count(t, m, `SELECT count(*) FROM alert_events WHERE status='firing'`, 4)
	count(t, m, `SELECT count(*) FROM alert_events WHERE target_type='orphan_instance' AND message LIKE '发现未记录的实例%'`, 2)
	m = New(m.Deps)
	orphans = orphans[1:]
	backups = append(backups, Outcome{ID: "bak_success", Status: "succeeded", FinishedAt: now.Add(2 * time.Second)})
	upgrades = append(upgrades, Outcome{ID: "job_next", InstanceID: "ins_2", Status: "succeeded", FinishedAt: now.Add(2 * time.Second)})
	if err := m.reconcile(t.Context(), now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	count(t, m, `SELECT count(*) FROM alert_events WHERE status='resolved'`, 3)
	count(t, m, `SELECT count(*) FROM alert_events WHERE status='firing' AND target_id='nod_b/ins_1'`, 1)
}

type fakeTraffic struct {
	loc         *time.Location
	gotScope    stats.Scope
	from, until time.Time
	total       stats.Traffic
}

func (f *fakeTraffic) Location(context.Context) (*time.Location, error) { return f.loc, nil }
func (f *fakeTraffic) Total(_ context.Context, s stats.Scope, from, until time.Time) (stats.Traffic, error) {
	f.gotScope, f.from, f.until = s, from, until
	return f.total, nil
}
func TestTrafficUsesStatisticsCalendar(t *testing.T) {
	m := fixture(t)
	source := &fakeTraffic{loc: time.FixedZone("configured", 8*60*60), total: stats.Traffic{BytesIn: 40, BytesOut: 60}}
	m.Stats = source
	create(t, m.createRule, `{"type":"traffic_threshold","name":"traffic","channel_ids":[],"params":{"traffic_bytes":100,"traffic_period":"month","target_ids":["tun_1"]}}`)
	at := time.Date(2026, 3, 31, 16, 1, 0, 0, time.UTC)
	if err := m.reconcile(t.Context(), at); err != nil {
		t.Fatal(err)
	}
	if source.gotScope.TunnelID != "tun_1" || !source.from.Equal(time.Date(2026, 3, 31, 16, 0, 0, 0, time.UTC)) || !source.until.Equal(time.Date(2026, 4, 30, 16, 0, 0, 0, time.UTC)) {
		t.Fatal("wrong configured month window")
	}
	count(t, m, `SELECT count(*) FROM alert_events WHERE status='firing' AND target_id='tun_1'`, 1)
	source.total = stats.Traffic{BytesIn: 30, BytesOut: 40}
	if err := m.reconcile(t.Context(), source.until); err != nil {
		t.Fatal(err)
	}
	count(t, m, `SELECT count(*) FROM alert_events WHERE status='resolved'`, 1)
}

func TestRestartGraceAndCooldownReset(t *testing.T) {
	m := fixture(t)
	base := time.Now().Truncate(time.Millisecond)
	key, _ := create(t, m.createRule, `{"type":"node_offline","name":"nodes","channel_ids":[],"for_seconds":30}`)
	exec(t, m, `INSERT INTO alert_conditions(rule_id,target_type,target_id,since_at) VALUES(?,'node','nod_1',?)`, key, base.Add(-time.Hour).UnixMilli())
	f := &fakeNodes{[]node.Node{{ID: "nod_1", Name: "edge"}}}
	m.Nodes = f
	m.started = base
	check := func(seconds int) {
		t.Helper()
		if err := m.reconcile(t.Context(), base.Add(time.Duration(seconds)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	check(0)
	check(65)
	count(t, m, `SELECT count(*) FROM alert_conditions`, 0)
	count(t, m, `SELECT count(*) FROM alert_events`, 0)
	f.now[0].Online = true
	check(70)
	f.now[0].Online = false
	check(75)
	check(104)
	count(t, m, `SELECT count(*) FROM alert_events`, 0)
	check(105)
	count(t, m, `SELECT count(*) FROM alert_events WHERE status='firing'`, 1)
	exec(t, m, `UPDATE alert_events SET fired_at=?`, base.Add(-time.Minute).UnixMilli())
	call(t, m.updateRule, key, `{"enabled":false}`, 200)
	call(t, m.updateRule, key, `{"enabled":true}`, 200)
	check(110)
	check(140)
	count(t, m, `SELECT count(*) FROM alert_events WHERE status='firing'`, 1)
}

type fakeInstanceList struct {
	instance.Service
	rows []instance.Instance
	err  error
}

func (f *fakeInstanceList) List(context.Context) ([]instance.Instance, error) { return f.rows, f.err }
func (f *fakeInstanceList) Get(_ context.Context, key string) (instance.Instance, error) {
	for _, r := range f.rows {
		if key == r.ID {
			return r, nil
		}
	}
	return instance.Instance{}, apierr.NotFound("实例")
}
func TestCrashLoopAndStableRecovery(t *testing.T) {
	m := fixture(t)
	f := &fakeInstanceList{rows: []instance.Instance{{ID: "ins_1", DesiredState: protocol.DesiredRunning}, {ID: "ins_2", DesiredState: protocol.DesiredRunning, ActualState: "starting"}}}
	m.Instances = f
	create(t, m.createRule, `{"type":"instance_down","name":"crash","channel_ids":[],"for_seconds":60}`)
	now := time.Now().Truncate(time.Millisecond)
	at := func(sec int, state string) {
		t.Helper()
		f.rows[0].ActualState = state
		if err := m.reconcile(t.Context(), now.Add(time.Duration(sec)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	at(0, "failed")
	at(20, "starting")
	at(35, "failed")
	at(60, "starting")
	count(t, m, `SELECT count(*) FROM alert_events WHERE status='firing'`, 1)
	at(65, "running")
	at(70, "failed")
	at(120, "running")
	count(t, m, `SELECT count(*) FROM alert_events WHERE status='firing'`, 2)
	at(135, "running")
	count(t, m, `SELECT count(*) FROM alert_events WHERE status='firing'`, 1)
}

func TestSourceUnavailablePartialAndReadOnly(t *testing.T) {
	m := fixture(t)
	m.Deployments = func(context.Context) ([]DeploymentRef, error) {
		return nil, apierr.NotImplemented("fixture-provider-private-message")
	}
	key, body := create(t, m.createRule, `{"type":"deploy_failed","name":"deploy","enabled":false,"channel_ids":[]}`)
	assert := func(body, want string) {
		t.Helper()
		if !strings.Contains(body, `"source_status":"`+want+`"`) || strings.Contains(body, "fixture-provider-private-message") {
			t.Fatalf("unexpected source projection: %s", body)
		}
	}
	assert(body, "unavailable")
	assert(call(t, m.updateRule, key, `{"enabled":true}`, 200), "unavailable")
	m.Deployments = func(context.Context) ([]DeploymentRef, error) { return []DeploymentRef{}, nil }
	if err := m.reconcile(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	assert(call(t, m.listRules, "", "", 200), "ok")
	m.Instances = &fakeInstanceList{}
	_, body = create(t, m.createRule, `{"type":"instance_down","name":"instances","channel_ids":[]}`)
	assert(body, "partial")
	req := httptest.NewRequest("POST", "/", strings.NewReader(`{"source_status":"ok"}`))
	req.SetPathValue("id", key)
	if err := m.updateRule(httptest.NewRecorder(), req); apierr.From(err).Status != 400 {
		t.Fatalf("writable source status: %v", err)
	}
}

type fakeSettings struct{ days int }

func (f fakeSettings) Get(context.Context) (settings.Settings, error) {
	return settings.Settings{EventRetentionDays: f.days}, nil
}
func TestRollbackRetentionAndRestore(t *testing.T) {
	m := fixture(t)
	m.Settings = fakeSettings{days: 1}
	m.Nodes = &fakeNodes{[]node.Node{{ID: "nod_1"}}}
	c, _ := create(t, m.createChannel, `{"name":"hook","type":"webhook","webhook":{"url":"https://example.com/"}}`)
	key, _ := create(t, m.createRule, `{"type":"node_offline","name":"off","for_seconds":10,"channel_ids":["`+c+`"]}`)
	now := time.Now().Truncate(time.Millisecond)
	future := now.Add(48 * time.Hour).UnixMilli()
	old := now.Add(-48 * time.Hour).UnixMilli()
	exec(t, m, `INSERT INTO alert_conditions(rule_id,target_type,target_id,since_at) VALUES(?,'node','nod_1',?)`, key, future)
	exec(t, m, `INSERT INTO alert_events(id,rule_id,rule_type,target_type,target_id,status,message,fired_at,resolved_at) VALUES('future',?,'node_offline','node','nod_1','resolved','future',?,?),('old',?,'node_offline','node','nod_2','resolved','old',?,?),('pending',?,'node_offline','node','nod_3','resolved','pending',?,?)`, key, future, future, key, old, old, key, old, old)
	exec(t, m, `INSERT INTO alert_deliveries(id,event_id,channel_id,kind,status,created_at,next_attempt_at,lease_until,lease_id) VALUES('waiting','pending',?,'resolved','pending',?,?,?,'future-lease')`, c, future, future, future)
	exec(t, m, `UPDATE alert_channels SET pause_until=?,pause_started_at=? WHERE id=?`, future, future, c)
	exec(t, m, `INSERT INTO alert_login_buckets VALUES(?,5)`, future)
	if err := m.maintain(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	count(t, m, `SELECT count(*) FROM alert_login_buckets`, 0)
	if err := m.prune(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	count(t, m, `SELECT count(*) FROM alert_events WHERE id='old'`, 0)
	count(t, m, `SELECT count(*) FROM alert_events WHERE id='pending'`, 1)
	j, err := m.claimAt(t.Context(), now)
	if err != nil || j.key != "waiting" {
		t.Fatalf("rollback stopped send queue: %s %v", j.key, err)
	}
	if err := m.finish(t.Context(), j, now, failure(deliveryCanceled, "shutdown")); err != nil {
		t.Fatal(err)
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE id='waiting' AND attempts=0 AND lease_id IS NULL`, 1)
	for _, seconds := range []int{0, 10} {
		if err := m.reconcile(t.Context(), now.Add(time.Duration(seconds)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	count(t, m, `SELECT count(*) FROM alert_events WHERE status='firing'`, 1)
	if err := ResetAfterRestore(t.Context(), m.DB); err != nil {
		t.Fatal(err)
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='pending'`, 0)
	count(t, m, `SELECT count(*) FROM alert_channels WHERE pause_until IS NOT NULL`, 0)
}

func TestRecoveryDisabledStillDeliversOriginalAfterRatePause(t *testing.T) {
	m := fixture(t)
	ctx := t.Context()
	c, _ := create(t, m.createChannel, `{"name":"tg","type":"telegram","telegram":{"chat_id":"42","bot_token":"fixture"}}`)
	f := &fakeNodes{now: []node.Node{{ID: "nod_1", Name: "edge"}}}
	m.Nodes = f
	create(t, m.createRule, `{"name":"nodes","type":"node_offline","notify_recovery":false,"channel_ids":["`+c+`"]}`)
	now := time.Now().Truncate(time.Millisecond)
	if err := m.reconcile(ctx, now); err != nil {
		t.Fatal(err)
	}
	j, err := m.claimAt(ctx, now.Add(batchWindow))
	if err != nil || j.key == "" {
		t.Fatal("claim", err)
	}
	if err := m.finish(ctx, j, now.Add(batchWindow), &deliveryError{class: deliveryRate, message: "fixture 429", delay: time.Minute}); err != nil {
		t.Fatal(err)
	}
	f.now[0].Online = true
	if err := m.reconcile(ctx, now.Add(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE kind='resolved'`, 0)
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE kind='firing' AND status='pending'`, 1)
	at := now.Add(batchWindow + time.Minute)
	j, err = m.claimAt(ctx, at)
	if err != nil || j.payload.Kind != "firing" || !strings.Contains(j.payload.Message, "现已恢复") || !strings.Contains(j.payload.Message, now.UTC().Format(time.RFC3339)) {
		t.Fatalf("missing original alert or its timeline: %+v %v", j.payload, err)
	}
	var received atomic.Bool
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		received.Store(strings.Contains(body["text"], "现已恢复"))
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer mock.Close()
	m.sender.telegramBase = mock.URL
	if result := m.deliver(ctx, j); result != nil {
		t.Fatal(result)
	}
	if !received.Load() {
		t.Fatal("recipient never received merged firing")
	}
	if err := m.finish(ctx, j, at, nil); err != nil {
		t.Fatal(err)
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='sent' AND kind='firing'`, 1)
}

func TestOutcomeWatermarkSurvivesRollbackAndUpgradeDeletion(t *testing.T) {
	m := fixture(t)
	f := &fakeInstanceList{rows: []instance.Instance{{ID: "ins_1"}}}
	m.Instances = f
	before := time.Now().Add(time.Hour)
	earlier := time.Now().Add(-time.Hour)
	backups := []Outcome{{ID: "old", Status: "failed", Sequence: 10, FinishedAt: before}}
	upgrades := []Outcome{{ID: "old", InstanceID: "ins_1", Status: "failed", FinishedAt: before}}
	m.Backups = func(context.Context) ([]Outcome, error) { return backups, nil }
	m.Upgrades = func(context.Context) ([]Outcome, error) { return upgrades, nil }
	create(t, m.createRule, `{"name":"backup","type":"backup_failed","channel_ids":[]}`)
	create(t, m.createRule, `{"name":"upgrade","type":"upgrade_failed","channel_ids":[]}`)
	if err := m.reconcile(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	count(t, m, `SELECT count(*) FROM alert_events`, 0)
	backups = append(backups, Outcome{ID: "new", Status: "failed", Sequence: 11, FinishedAt: earlier})
	upgrades = []Outcome{{ID: "old", InstanceID: "ins_1", Status: "failed", FinishedAt: earlier}} // O4 returns only its latest result for this instance.
	if err := m.reconcile(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	count(t, m, `SELECT count(*) FROM alert_events WHERE status='firing'`, 2)
	f.rows = nil
	if err := m.reconcile(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	count(t, m, `SELECT count(*) FROM alert_events WHERE status='resolved' AND rule_type='upgrade_failed'`, 1)
}

func TestUpgradeParentRowsDoNotReportHealthySource(t *testing.T) {
	m := fixture(t)
	m.Instances = &fakeInstanceList{rows: []instance.Instance{{ID: "ins_1"}}}
	m.Upgrades = func(context.Context) ([]Outcome, error) {
		return []Outcome{{ID: "legacy-parent", Status: "partial"}}, nil
	}
	_, body := create(t, m.createRule, `{"name":"upgrade","type":"upgrade_failed","channel_ids":[]}`)
	if !strings.Contains(body, `"source_status":"unavailable"`) || strings.Contains(body, "legacy-parent") {
		t.Fatalf("legacy source projected as working: %s", body)
	}
}
