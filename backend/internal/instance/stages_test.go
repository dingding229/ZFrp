package instance

import (
	"database/sql"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/events"
)

func TestApplyStages(t *testing.T) {
	m := upgradeStore(t)
	m.stages = make(map[string]applyStage)
	m.execUpgradeTest(t, "INSERT INTO nodes(id,name,role,created_at,updated_at) VALUES('other','other','hybrid',0,0)")
	add := func(rev int64, cmd, typ string) {
		t.Helper()
		m.seedUpgradeRevision(t, rev, "0.72.1", "apply", revPending, cmd, content{Seq: rev})
		m.execUpgradeTest(t, `INSERT INTO node_commands(id,node_id,instance_id,type,payload_enc,status,created_at,expires_at)
			VALUES(?,'n','i',?,X'32','sent',0,1)`, cmd, typ)
		m.execUpgradeTest(t, "UPDATE instances SET latest_revision=? WHERE id='i'", rev)
	}
	add(2, "old", "instance.apply")
	add(3, "upgrade", "instance.upgrade")
	sub := m.Bus.Subscribe(32)
	defer sub.Close()
	progress := func(nid, cmd, stage string) {
		t.Helper()
		e, err := protocol.NewEnvelope("progress", protocol.TypeProgress, cmd, protocol.Progress{Stage: stage})
		if err != nil {
			t.Fatal(err)
		}
		if err := m.onProgress(t.Context(), nid, e); err != nil {
			t.Fatal(err)
		}
	}
	check := func(status, stage string, eventsN int) *time.Time {
		t.Helper()
		i, err := m.Lookup(t.Context(), m.DB, "i")
		if err != nil {
			t.Fatal(err)
		}
		if i.Sync.Status != status || i.Sync.Stage != stage || (i.Sync.StageAt != nil) != (stage != "") {
			t.Fatalf("want %s/%s; got %+v", status, stage, i.Sync)
		}
		count := 0
		for len(sub.C) > 0 {
			if e := <-sub.C; e.Topic == events.InstanceChanged && e.EntityID == "i" {
				count++
			}
		}
		if count != eventsN {
			t.Fatalf("instance.changed: want %d, got %d", eventsN, count)
		}
		return i.Sync.StageAt
	}
	progress("n", "upgrade", "checking")
	check("applying", "", 1)
	add(4, "current", "instance.apply")
	progress("other", "current", "downloading")
	progress("n", "old", "checking")
	progress("n", "current", "invalid")
	check("pending", "", 0)
	progress("n", "current", "downloading")
	first := check("applying", "downloading", 1)
	progress("n", "current", "verifying")
	second := check("applying", "verifying", 1)
	progress("n", "current", "downloading")
	progress("n", "current", "verifying")
	if got := check("applying", "verifying", 0); !got.Equal(*second) || got.Before(*first) {
		t.Fatalf("duplicate/backward stage changed stage_at: %v", got)
	}
	m.clearStagesOnConnect("other")
	check("applying", "verifying", 0)
	m.clearStagesOnConnect("n")
	check("applying", "", 1)
	progress("n", "current", "downloading")
	check("applying", "downloading", 1)
	progress("n", "current", "checking")
	check("applying", "checking", 1)

	if err := m.update(t.Context(), func(tx *sql.Tx, c *change) error {
		r, err := getRow(t.Context(), tx, "i")
		if err != nil {
			return err
		}
		return m.setRevision(t.Context(), tx, c, r, revFailed, protocol.ErrInterrupted, "测试失败")
	}); err != nil {
		t.Fatal(err)
	}
	progress("n", "current", "checking")
	check("failed", "", 1)
	if len(m.stages) != 0 {
		t.Fatal("terminal progress retained in memory")
	}
	add(5, "closed-command", "instance.apply")
	m.execUpgradeTest(t, "UPDATE node_commands SET status='expired' WHERE id='closed-command'")
	progress("n", "closed-command", "checking")
	check("pending", "", 0)
	add(6, "live", "instance.apply")
	progress("n", "live", "switching")
	check("applying", "switching", 1)
	add(7, "replacement", "instance.apply")
	progress("n", "live", "checking")
	check("pending", "", 0)
}

func TestReconnectReplacesOnlyApplyWithExplicitRedeploy(t *testing.T) {
	for _, tc := range []struct {
		name, reason, kind, status string
		wantReplace                bool
	}{
		{"in-flight apply", reasonRedeploy, "instance.apply", "sent", true},
		{"unsent apply", reasonRedeploy, "instance.apply", "pending", true},
		{"ordinary edits", "frps.update", "instance.apply", "sent", false},
		{"no request", "", "instance.apply", "sent", false},
		{"upgrade", reasonRedeploy, "instance.upgrade", "sent", false},
		{"finished command", reasonRedeploy, "instance.apply", "succeeded", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := upgradeStore(t)
			m.seedUpgradeRevision(t, 2, "0.72.1", "apply", revApplying, "inflight", content{Seq: 2})
			m.execUpgradeTest(t, "UPDATE instances SET latest_revision=2 WHERE id='i'")
			if tc.reason != "" {
				m.execUpgradeTest(t, "UPDATE instances SET deploy_requested_at=1, deploy_reason=? WHERE id='i'", tc.reason)
			}
			m.execUpgradeTest(t, `INSERT INTO node_commands(id,node_id,instance_id,type,payload_enc,status,created_at,expires_at)
				VALUES('inflight','n','i',?,X'32',?,0,1)`, tc.kind, tc.status)
			if err := m.update(t.Context(), func(tx *sql.Tx, c *change) error {
				r, err := getRow(t.Context(), tx, "i")
				if err != nil {
					return err
				}
				return m.replaceApplyOnReconnect(t.Context(), tx, c, &r)
			}); err != nil {
				t.Fatal(err)
			}
			r, err := getRow(t.Context(), m.DB, "i")
			if err != nil {
				t.Fatal(err)
			}
			var cmdStatus string
			if err := m.DB.QueryRowContext(t.Context(), "SELECT status FROM node_commands WHERE id='inflight'").Scan(&cmdStatus); err != nil {
				t.Fatal(err)
			}
			wantRevision, wantCommand := revApplying, tc.status
			if tc.wantReplace {
				wantRevision, wantCommand = revSuperseded, "expired"
			}
			if r.last.Status != wantRevision || cmdStatus != wantCommand || r.requested != (tc.reason != "") || r.reason != tc.reason {
				t.Fatalf("revision=%s, command=%s, requested=%t (%s)", r.last.Status, cmdStatus, r.requested, r.reason)
			}
		})
	}
}

func TestRedeployRequestTakesPrecedenceOverResync(t *testing.T) {
	m := upgradeStore(t)
	m.execUpgradeTest(t, "UPDATE instances SET deploy_requested_at=1, deploy_reason=? WHERE id='i'", reasonResync)
	if err := m.DB.Tx(t.Context(), func(tx *sql.Tx) error {
		return m.RequestDeploy(t.Context(), tx, "i", reasonRedeploy)
	}); err != nil {
		t.Fatal(err)
	}
	r, err := getRow(t.Context(), m.DB, "i")
	if err != nil || r.reason != reasonRedeploy || !r.requested {
		t.Fatalf("explicit redeploy was not kept: reason=%q, requested=%v, err=%v", r.reason, r.requested, err)
	}
}

func TestReconnectRespectsApplyBarriers(t *testing.T) {
	for _, tc := range []struct {
		name, kind, status, instanceID, nodeID string
		before, expired, keeps                 bool
	}{
		{"control", "instance.control", "pending", "i", "n", false, false, true},
		{"sent remove", "instance.remove", "sent", "i", "n", false, false, true},
		{"upgrade", "instance.upgrade", "pending", "i", "n", false, false, true},
		{"control before apply", "instance.control", "sent", "i", "n", true, false, false},
		{"finished control", "instance.control", "succeeded", "i", "n", false, false, false},
		{"expired control", "instance.control", "sent", "i", "n", false, true, false},
		{"other instance", "instance.control", "pending", "j", "n", false, false, false},
		{"other node", "instance.control", "pending", "i", "other", false, false, false},
		{"later apply", "instance.apply", "sent", "i", "n", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := upgradeStore(t)
			m.execUpgradeTest(t, "INSERT INTO nodes(id,name,role,created_at,updated_at) VALUES('other','other','hybrid',0,0)")
			m.seedUpgradeRevision(t, 2, "0.72.1", "apply", revApplying, "inflight", content{Seq: 2})
			m.execUpgradeTest(t, "UPDATE instances SET latest_revision=2,deploy_requested_at=1,deploy_reason=? WHERE id='i'", reasonRedeploy)
			addBarrier := func() {
				expires := time.Now().Add(time.Hour).UnixMilli()
				if tc.expired {
					expires = 1
				}
				m.execUpgradeTest(t, `INSERT INTO node_commands(id,node_id,instance_id,type,payload_enc,status,created_at,expires_at)
					VALUES('candidate',?,?,?,X'32',?,0,?)`, tc.nodeID, tc.instanceID, tc.kind, tc.status, expires)
			}
			if tc.before {
				addBarrier()
			}
			m.execUpgradeTest(t, `INSERT INTO node_commands(id,node_id,instance_id,type,payload_enc,status,created_at,expires_at)
				VALUES('inflight','n','i','instance.apply',X'32','sent',0,?)`, time.Now().Add(time.Hour).UnixMilli())
			if !tc.before {
				addBarrier()
			}
			if err := m.update(t.Context(), func(tx *sql.Tx, c *change) error {
				r, err := getRow(t.Context(), tx, "i")
				if err != nil {
					return err
				}
				return m.replaceApplyOnReconnect(t.Context(), tx, c, &r)
			}); err != nil {
				t.Fatal(err)
			}
			r, err := getRow(t.Context(), m.DB, "i")
			want := revSuperseded
			if tc.keeps {
				want = revApplying
			}
			if err != nil || r.last.Status != want || !r.requested {
				t.Fatalf("revision=%s, requested=%v, want %s: %v", r.last.Status, r.requested, want, err)
			}
		})
	}
}
