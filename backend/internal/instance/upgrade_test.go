package instance

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

var testUpgradePin = strings.Repeat("ab", 32)

func upgradeStore(t *testing.T) *Module {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "upgrade.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	box, err := secret.NewBox(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	m := &Module{Deps: Deps{DB: db, Secrets: box, Bus: events.NewBus()}, wake: make(chan struct{}, 1), nudged: map[string]time.Time{}}
	m.execUpgradeTest(t, "INSERT INTO nodes(id,name,role,created_at,updated_at) VALUES('n','n','hybrid',0,0)")
	m.execUpgradeTest(t, "INSERT INTO instances(id,node_id,kind,name,desired_version,actual_version,actual_state,latest_revision,applied_revision,created_at,updated_at) VALUES('i','n','frps','i','0.72.1','0.72.1','running',1,1,0,0)")
	m.seedUpgradeRevision(t, 1, "0.72.1", "apply", "applied", "", content{AssetSHA256: testUpgradePin, Seq: 1})
	return m
}

func (m *Module) execUpgradeTest(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := m.DB.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func (m *Module) seedUpgradeRevision(t *testing.T, rev int64, version, reason, status, cmd string, c content) {
	t.Helper()
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	m.execUpgradeTest(t, "INSERT INTO config_revisions(instance_id,revision,content_enc,content_sha256,frp_version,reason,status,command_id,created_at) VALUES('i',?,?,'digest',?,?,?,?,0)", rev, m.Secrets.Seal(contentContext("i", rev), raw), version, reason, status, cmd)
}

func TestLateUpgradeOnlyAdoptedWithoutNewerVersionIntent(t *testing.T) {
	for _, tc := range []struct {
		name                                      string
		newer, badDigest, restored, pruned, abort bool
	}{
		{name: "expired but no newer version"}, {name: "expired command history was cleaned", pruned: true}, {name: "newer upgrade already queued", newer: true},
		{name: "unproven revision", badDigest: true}, {name: "restored command", restored: true}, {name: "rollback suppresses event", abort: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := upgradeStore(t)
			m.seedUpgradeRevision(t, 2, "0.73.0", reasonUpgrade, revSuperseded, "upgrade", content{AssetSHA256: testUpgradePin, Seq: 2, PreviousVersion: "0.72.1"})
			reason := "expired"
			if tc.restored {
				reason = "restored"
			}
			m.execUpgradeTest(t, "INSERT INTO node_commands(id,node_id,instance_id,type,payload_enc,status,error_code,created_at,expires_at) VALUES('upgrade','n','i','instance.upgrade',X'32','expired',?,0,1)", reason)
			if tc.pruned {
				m.execUpgradeTest(t, "UPDATE config_revisions SET error_code='expired' WHERE command_id='upgrade'")
				m.execUpgradeTest(t, "DELETE FROM node_commands WHERE id='upgrade'")
			}
			latest := 2
			if tc.newer {
				latest = 3
				m.seedUpgradeRevision(t, 3, "0.74.0", reasonUpgrade, revPending, "newer", content{AssetSHA256: testUpgradePin, Seq: 3, PreviousVersion: "0.72.1"})
			}
			m.execUpgradeTest(t, "UPDATE instances SET latest_revision=?,latest_seq=?", latest, latest)
			rep := protocol.InstanceReport{InstanceID: "i", Kind: protocol.KindFRPS, State: protocol.StateRunning, DesiredState: protocol.DesiredRunning, FRPVersion: "0.73.0", AppliedRevision: 2, HighestRevision: 2, HighestSeq: 2, AppliedDigest: "digest"}
			if tc.badDigest {
				rep.AppliedDigest = "unknown"
			}
			sub := m.Bus.Subscribe(16)
			defer sub.Close()
			if tc.abort {
				m.execUpgradeTest(t, "CREATE TRIGGER abort_report BEFORE UPDATE OF observed_seq ON instances BEGIN SELECT RAISE(ABORT,'test rollback'); END")
			}
			for range 2 {
				if err := m.reconcile(t.Context(), "n", []protocol.InstanceReport{rep}, false, fromStatus); (err != nil) != tc.abort {
					t.Fatal(err)
				}
			}
			r, err := getRow(t.Context(), m.DB, "i")
			if err != nil {
				t.Fatal(err)
			}
			want, n := "0.73.0", 1
			if tc.newer || tc.badDigest || tc.restored || tc.abort {
				want, n = "0.72.1", 0
			}
			var count int
			var commandStatus string
			if err := m.DB.QueryRow("SELECT COUNT(*) FROM node_events WHERE type='instance.upgrade_observed'").Scan(&count); err != nil {
				t.Fatal(err)
			}
			if err := m.DB.QueryRow("SELECT COALESCE(MAX(status),'') FROM node_commands WHERE id='upgrade'").Scan(&commandStatus); err != nil {
				t.Fatal(err)
			}
			wantCommand := "expired"
			if tc.pruned {
				wantCommand = ""
			}
			published := 0
			for len(sub.C) > 0 {
				event := <-sub.C
				if event.Topic == events.NodeEvent {
					published++
					e, ok := event.Data.(node.Event)
					if !ok || event.EntityID != "n" || e.ID != "evt_upgrade_upgrade" || e.Type != "instance.upgrade_observed" {
						t.Fatal(event)
					}
				}
			}
			if published != n {
				t.Fatalf("published %d node events, expected %d", published, n)
			}
			if r.DesiredVersion != want || count != n || commandStatus != wantCommand {
				t.Fatal(r.DesiredVersion, count, commandStatus)
			}
		})
	}
}

type pinResolver struct {
	current     string
	strictCalls int
}

func (p *pinResolver) Resolve(context.Context, string, string, string) (protocol.Asset, error) {
	p.strictCalls++
	return protocol.Asset{}, apierr.Conflict("release_checksum_changed", "quarantined")
}
func (p *pinResolver) ResolveForCurrent(_ context.Context, v, _, _ string) (protocol.Asset, error) {
	return protocol.Asset{Version: v, SHA256: p.current}, nil
}

func TestOnlyVerifiedRunningRevisionCanResolveQuarantinedVersion(t *testing.T) {
	m := upgradeStore(t)
	p := &pinResolver{current: testUpgradePin}
	m.assets = p
	n := node.Node{OS: "linux", Arch: "amd64"}
	try := func(ok bool) {
		t.Helper()
		r, err := getRow(t.Context(), m.DB, "i")
		if err != nil {
			t.Fatal(err)
		}
		a, pin, err := m.resolveDeployment(t.Context(), r, n)
		if ok && (err != nil || pin != testUpgradePin || a.SHA256 != testUpgradePin) {
			t.Fatal(a, pin, err)
		}
		if !ok && (err == nil || pin != "" || apierr.From(err).Code != "release_checksum_changed") {
			t.Fatal(a, pin, err)
		}
	}
	try(true)
	p.current = strings.Repeat("ff", 32)
	try(false)
	p.current = testUpgradePin
	m.execUpgradeTest(t, "UPDATE instances SET actual_state='stopped'")
	try(false)
	m.execUpgradeTest(t, "UPDATE instances SET actual_state='running', applied_revision=0")
	try(false)
	if p.strictCalls != 3 {
		t.Fatal(p.strictCalls)
	}
}

type deployReadinessGateway struct {
	node.Gateway
	ready     bool
	installed []string
}

func (g *deployReadinessGateway) Online(string) bool         { return true }
func (g *deployReadinessGateway) ReadyForDeploy(string) bool { return g.ready }
func (g *deployReadinessGateway) Enqueue(_ context.Context, _ store.Querier, _ string, _ protocol.Type, payload any) (string, error) {
	g.installed = append(g.installed, payload.(protocol.InstanceApply).Asset.Version)
	return "apply_after_hello", nil
}

type deployReadinessNodes struct {
	node.Service
	onGet func()
}

func (n *deployReadinessNodes) Get(context.Context, string) (node.Node, error) {
	if n.onGet != nil {
		n.onGet()
	}
	return node.Node{Capabilities: []string{"frps"}, OS: "linux", Arch: "amd64"}, nil
}

type deployReadinessAssets struct{}

func (deployReadinessAssets) Resolve(_ context.Context, v, _, _ string) (protocol.Asset, error) {
	return protocol.Asset{Version: v, SHA256: testUpgradePin}, nil
}

type deployReadinessRenderer struct{}

func (deployReadinessRenderer) Render(context.Context, store.Querier, string) (Rendered, error) {
	return Rendered{Config: "{}", AuthToken: "test"}, nil
}

func TestDeployWaitsForReconciliationBeforeAndAfterAssetResolution(t *testing.T) {
	m := upgradeStore(t)
	g, n := &deployReadinessGateway{}, &deployReadinessNodes{}
	m.Gateway, m.Nodes, m.assets = g, n, deployReadinessAssets{}
	m.renderers = map[protocol.Kind]Renderer{protocol.KindFRPS: deployReadinessRenderer{}}
	m.seedUpgradeRevision(t, 2, "0.73.0", reasonUpgrade, revSuperseded, "upgrade", content{AssetSHA256: testUpgradePin, Seq: 2, PreviousVersion: "0.72.1"})
	m.execUpgradeTest(t, "UPDATE config_revisions SET error_code='expired' WHERE command_id='upgrade'")
	m.execUpgradeTest(t, "UPDATE instances SET latest_revision=2,latest_seq=2,deploy_requested_at=1,deploy_reason=?", reasonRedeploy)
	if err := m.deployAll(t.Context()); err != nil || len(g.installed) != 0 {
		t.Fatal("handshake queued an old-version apply", g.installed, err)
	}
	g.ready = true
	n.onGet = func() { g.ready = false } // Connection is replaced while the asset is resolved, before the write transaction.
	if err := m.deployAll(t.Context()); err != nil || len(g.installed) != 0 {
		t.Fatal("replacement queued an old-version apply", g.installed, err)
	}
	rep := protocol.InstanceReport{InstanceID: "i", Kind: protocol.KindFRPS, State: protocol.StateRunning, DesiredState: protocol.DesiredRunning, FRPVersion: "0.73.0", AppliedRevision: 2, HighestRevision: 2, HighestSeq: 2, AppliedDigest: "digest"}
	if err := m.reconcile(t.Context(), "n", []protocol.InstanceReport{rep}, true, fromHello); err != nil {
		t.Fatal(err)
	}
	n.onGet = nil
	g.ready = true
	if err := m.deployAll(t.Context()); err != nil || len(g.installed) != 1 || g.installed[0] != "0.73.0" {
		t.Fatal("did not deploy the version adopted by hello", g.installed, err)
	}
}

func seedCompletedUpgrade(t *testing.T, m *Module, status string) protocol.InstanceReport {
	t.Helper()
	m.seedUpgradeRevision(t, 2, "0.73.0", reasonUpgrade, status, "upgrade", content{AssetSHA256: testUpgradePin, Seq: 2, PreviousVersion: "0.72.1"})
	m.execUpgradeTest(t, "UPDATE instances SET latest_revision=2,latest_seq=2")
	return protocol.InstanceReport{InstanceID: "i", Kind: protocol.KindFRPS, State: protocol.StateRunning, DesiredState: protocol.DesiredRunning, FRPVersion: "0.73.0", AppliedRevision: 2, HighestRevision: 2, HighestSeq: 2, AppliedDigest: "digest"}
}

func TestLateCompletedUpgradeDoesNotDowngradeStoppedOrStartingInstance(t *testing.T) {
	for _, state := range []protocol.State{protocol.StateStopped, protocol.StateStarting} {
		t.Run(string(state), func(t *testing.T) {
			m := upgradeStore(t)
			rep := seedCompletedUpgrade(t, m, revSuperseded)
			rep.State = state
			if state == protocol.StateStopped {
				rep.DesiredState = protocol.DesiredStopped
				m.execUpgradeTest(t, "UPDATE instances SET desired_state='stopped'")
			}
			m.execUpgradeTest(t, "UPDATE config_revisions SET error_code='expired' WHERE revision=2")
			m.execUpgradeTest(t, "UPDATE instances SET deploy_requested_at=1,deploy_reason=?", reasonRedeploy)
			if err := m.reconcile(t.Context(), "n", []protocol.InstanceReport{rep}, true, fromHello); err != nil {
				t.Fatal(err)
			}
			r, err := getRow(t.Context(), m.DB, "i")
			if err != nil || r.DesiredVersion != rep.FRPVersion || !r.requested {
				t.Fatal(r.DesiredVersion, r.requested, err)
			}
		})
	}
}

func TestReplayedUpgradeSuccessAfterAgentRestartUsesCommittedRevision(t *testing.T) {
	for _, state := range []protocol.State{protocol.StateStarting, protocol.StateFailed} {
		t.Run(string(state), func(t *testing.T) {
			m := upgradeStore(t)
			rep := seedCompletedUpgrade(t, m, revPending)
			rep.State = state
			e, err := protocol.NewEnvelope("result", protocol.TypeResult, "upgrade", protocol.ApplyResult{Report: rep, Method: "restart"})
			if err != nil {
				t.Fatal(err)
			}
			if err := m.DB.Tx(t.Context(), func(tx *sql.Tx) error { _, err := m.onUpgradeResult(t.Context(), tx, "n", e); return err }); err != nil {
				t.Fatal(err)
			}
			r, err := getRow(t.Context(), m.DB, "i")
			if err != nil || r.DesiredVersion != rep.FRPVersion || r.last.Status != revApplied {
				t.Fatal(r, err)
			}
		})
	}
}

func TestTerminalServerUpgradeSchedulesDependencyRecoveryOnce(t *testing.T) {
	for _, code := range []protocol.ErrorCode{protocol.ErrRolledBack, protocol.ErrConfigInvalid, protocol.ErrExpired} {
		t.Run(string(code), func(t *testing.T) {
			m := upgradeStore(t)
			m.Gateway = &deployReadinessGateway{ready: true}
			m.Nodes = &deployReadinessNodes{}
			m.assets = deployReadinessAssets{}
			m.renderers = map[protocol.Kind]Renderer{protocol.KindFRPS: deployReadinessRenderer{}}
			rep := seedCompletedUpgrade(t, m, revPending)
			rep.FRPVersion = "0.72.1"
			rep.AppliedRevision = 1
			if code == protocol.ErrExpired {
				m.execUpgradeTest(t, "UPDATE instances SET observed_seq=3")
				rep.HighestSeq = 3
			}
			e, err := protocol.NewEnvelope("result", protocol.TypeResult, "upgrade", protocol.ApplyResult{Report: rep})
			if err != nil {
				t.Fatal(err)
			}
			e.Error = &protocol.Error{Code: code}
			apply := func() {
				t.Helper()
				if err := m.DB.Tx(t.Context(), func(tx *sql.Tx) error { _, err := m.onUpgradeResult(t.Context(), tx, "n", e); return err }); err != nil {
					t.Fatal(err)
				}
			}
			apply()
			r, err := getRow(t.Context(), m.DB, "i")
			if err != nil || !r.requested {
				t.Fatalf("healthy old frps not scheduled for dependency recovery: %+v %v", r, err)
			}
			apply()
			after, err := getRow(t.Context(), m.DB, "i")
			if err != nil || after.request != r.request {
				t.Fatal("duplicate scheduled another recovery", after.request, err)
			}
			if err := m.deployAll(t.Context()); err != nil {
				t.Fatal(err)
			}
			applied, err := getRow(t.Context(), m.DB, "i")
			if err != nil || applied.LatestRevision != 3 || applied.last.Reason == reasonUpgrade {
				t.Fatal(applied, err)
			}
			// The ordinary apply succeeds on the already-running version. Dependency no longer waits.
			m.execUpgradeTest(t, "UPDATE config_revisions SET status='applied' WHERE revision=3")
			m.execUpgradeTest(t, "UPDATE instances SET applied_revision=3,control_command_id='' WHERE id='i'")
			if err := m.awaitDependency(t.Context(), m.DB, row{}, Rendered{DependsOn: "i"}); err != nil {
				t.Fatal(err)
			}
			apply()
			if got, err := getRow(t.Context(), m.DB, "i"); err != nil || got.requested || got.LatestRevision != 3 {
				t.Fatal(got, err)
			}
		})
	}
}
