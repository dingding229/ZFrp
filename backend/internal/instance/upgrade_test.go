package instance

import (
	"context"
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
		name                               string
		newer, badDigest, restored, pruned bool
	}{
		{name: "expired but no newer version"}, {name: "expired command history was cleaned", pruned: true}, {name: "newer upgrade already queued", newer: true},
		{name: "unproven revision", badDigest: true}, {name: "restored command", restored: true},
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
			for range 2 {
				if err := m.reconcile(t.Context(), "n", []protocol.InstanceReport{rep}, false, fromStatus); err != nil {
					t.Fatal(err)
				}
			}
			r, err := getRow(t.Context(), m.DB, "i")
			if err != nil {
				t.Fatal(err)
			}
			want, n := "0.73.0", 1
			if tc.newer || tc.badDigest || tc.restored {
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
