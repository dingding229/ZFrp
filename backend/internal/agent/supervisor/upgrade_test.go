package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin/frptest"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

func upgraded(a protocol.InstanceApply, asset protocol.Asset, revision int64) protocol.InstanceUpgrade {
	a.Asset, a.Revision, a.Seq = asset, revision, lastSeq.Add(1)
	a.Digest = protocol.ConfigDigest(a.Kind, asset.Version, a.Config, a.AuthToken)
	return protocol.InstanceUpgrade{JobID: "upg_test", Apply: a}
}

func supervisorUpgrade(t *testing.T, a *agentUnderTest, p protocol.InstanceUpgrade) (protocol.ApplyResult, *protocol.Error) {
	t.Helper()
	raw, e := a.exec(fmt.Sprintf("upgrade_%d", p.Apply.Seq), protocol.TypeInstanceUpgrade, p)
	var r protocol.ApplyResult
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	return r, e
}

func TestUpgradeCrashHelper(t *testing.T) {
	point := os.Getenv("O4_TEST_CRASH_POINT")
	if point == "" {
		return
	}
	var p protocol.InstanceUpgrade
	if err := json.Unmarshal([]byte(os.Getenv("O4_TEST_COMMAND")), &p); err != nil {
		t.Fatal(err)
	}
	a := startAgent(t, os.Getenv("O4_TEST_DIR"))
	frptest.Eventually(t, "child loaded old process", func() bool { return a.report(p.Apply.InstanceID).State == protocol.StateRunning })
	kill := func() { fmt.Println("crash:" + point); _ = syscall.Kill(os.Getpid(), syscall.SIGKILL) }
	a.inject.once(point, kill)
	if point == "downloading" {
		body, _ := json.Marshal(p)
		_, _ = a.Execute(t.Context(), fmt.Sprintf("upgrade_%d", p.Apply.Seq), protocol.TypeInstanceUpgrade, body, func(stage string) {
			if stage == point {
				kill()
			}
		})
	} else {
		_, _ = supervisorUpgrade(t, a, p)
	}
	t.Fatal("upgrade did not reach crash point")
}

func TestUpgradeRecoversAfterSIGKILL(t *testing.T) {
	if testing.Short() {
		t.Skip("需要官方 frp 程序")
	}
	target := frptest.Asset(t)
	for _, point := range []string{"downloading", "candidate", "marked", "renamed", "promoted", "upgrade-stopped-old", "ready", "activated", "done"} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			s := newSolo(t)
			// Same official archive under a distinct cache key keeps this fault matrix focused on process/disk boundaries.
			// Different official releases are exercised by TestE2EO4Upgrade.
			target := target
			target.Version = "0.72.2"
			p := upgraded(s.config(1, s.portA), target, 2)
			before := s.report("ins_s")
			s.stop()
			raw, _ := json.Marshal(p)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestUpgradeCrashHelper$")
			cmd.Env = append(os.Environ(), "O4_TEST_CRASH_POINT="+point, "O4_TEST_COMMAND="+string(raw), "O4_TEST_DIR="+s.Dir)
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), "crash:"+point) || !strings.Contains(err.Error(), "killed") {
				t.Fatalf("helper did not die by SIGKILL: %v %s", err, out)
			}
			frptest.Eventually(t, "killed agent left no listener", func() bool { return !open(s.portA) })
			s.reopen()
			want := int64(1)
			if point == "done" {
				want = 2
			}
			frptest.Eventually(t, "one consistent process after restart", func() bool {
				r := s.report("ins_s")
				return r.AppliedRevision == want && r.State == protocol.StateRunning && r.Epoch != before.Epoch && open(s.portA)
			})
			r, e := supervisorUpgrade(t, s.agentUnderTest, p)
			switch point {
			case "downloading", "candidate", "done":
				if e != nil || r.Report.AppliedRevision != 2 || r.Report.FRPVersion != target.Version {
					t.Fatal(r, e)
				}
			default:
				wantCode(t, e, protocol.ErrInterrupted)
				if r.Report.AppliedRevision != 1 || r.Report.FRPVersion == target.Version {
					t.Fatal(r)
				}
			}
			if _, err := os.Stat(filepath.Join(s.Dir, "versions", s.asset.Version+"-"+s.asset.SHA256, "frps")); err != nil {
				t.Fatal("rollback version was removed", err)
			}
		})
	}
}

func TestUpgradeRequiresExistingConfiguration(t *testing.T) {
	a := startAgent(t, t.TempDir())
	old := command("ins_missing", protocol.KindFRPS, 1, protocol.Asset{Version: "0.72.1"}, obj{"bindPort": 12345})
	target := upgraded(old, protocol.Asset{Version: "0.72.2"}, 2)
	_, e := supervisorUpgrade(t, a, target)
	wantCode(t, e, protocol.ErrInstanceNotFound)
	if len(a.Reports()) != 0 {
		t.Fatal(a.Reports())
	}
}

func TestUpgradeSlotSerializesInstancesBeyondDownload(t *testing.T) {
	s := newSolo(t)
	second := command("ins_second", protocol.KindFRPS, 1, s.asset, obj{"bindAddr": "127.0.0.1", "bindPort": frptest.Port(t)})
	s.mustApply(second)
	a := s.asset
	a.Version = "0.72.2" // Same real program for both; pin/cached path deliberately avoids the download lock.
	if e := s.versions.Ensure(t.Context(), a, nil); e != nil {
		t.Fatal(e)
	}
	first, next := upgraded(s.config(1, s.portA), a, 2), upgraded(second, a, 2)
	entered, release := make(chan struct{}), make(chan struct{})
	s.inject.once("marked", func() { close(entered); <-release })
	firstResult := make(chan *protocol.Error, 1)
	run := func(p protocol.InstanceUpgrade, progress func(string), out chan<- *protocol.Error) {
		raw, _ := json.Marshal(p)
		_, e := s.Execute(t.Context(), fmt.Sprintf("upgrade_%d", p.Apply.Seq), protocol.TypeInstanceUpgrade, raw, progress)
		out <- e
	}
	go run(first, nil, firstResult)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("first upgrade failed to reach switch")
	}
	verified := make(chan struct{})
	nextResult := make(chan *protocol.Error, 1)
	go run(next, func(stage string) {
		if stage == "verifying" {
			close(verified)
		}
	}, nextResult)
	select {
	case <-verified:
		close(release)
		t.Fatal("second upgrade crossed the switch barrier while first was active")
	case <-time.After(200 * time.Millisecond):
		close(release)
	}
	for _, result := range []chan *protocol.Error{firstResult, nextResult} {
		select {
		case e := <-result:
			if e != nil {
				t.Fatal(e)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("upgrade did not finish")
		}
	}
}

func TestUpgradeReportsRollbackFailureAndRecovers(t *testing.T) {
	s := newSolo(t)
	s.op("ins_s", func(i *instance) { i.s.time.ready = 600 * time.Millisecond })
	bad := idleFrp(t) // verify succeeds but this test-only process cannot be healthy.
	s.inject.set("restore-previous", -1)
	r, e := supervisorUpgrade(t, s.agentUnderTest, upgraded(s.config(1, s.portA), bad, 2))
	wantCode(t, e, protocol.ErrRollbackFailed)
	if r.Report.State != protocol.StateFailed || r.Report.AppliedRevision != 1 {
		t.Fatal(r)
	}
	s.inject.set("restore-previous", 0)
	s.onFirst("failed rollback recovered the prior listener")
}

func TestUpgradeRollsBackWhenCandidateExitsDuringObservation(t *testing.T) {
	s := newSolo(t, func(a *agentUnderTest) { a.time.upgradeStable = 3 * time.Second })
	before := s.report("ins_s")
	a := s.asset
	a.Version = "0.72.2"
	killed := make(chan error, 1)
	s.inject.once("ready", func() {
		s.mu.Lock()
		i := s.instances["ins_s"]
		s.mu.Unlock()
		p := i.proc.cmd.Process // This callback runs on the candidate's operation goroutine.
		time.AfterFunc(200*time.Millisecond, func() { killed <- p.Kill() })
	})
	r, e := supervisorUpgrade(t, s.agentUnderTest, upgraded(s.config(1, s.portA), a, 2))
	wantCode(t, e, protocol.ErrRolledBack)
	select {
	case err := <-killed:
		if err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("candidate never reached readiness before exiting")
	}
	if r.Report.FRPVersion != before.FRPVersion || r.Report.AppliedRevision != 1 || r.Report.Epoch == before.Epoch {
		t.Fatal(r)
	}
	s.onFirst("prior frps restarted after observing the candidate exit")
}

func TestUpgradeRollsBackWhenPreviouslyLoggedInClientCannotReconnect(t *testing.T) {
	l := newLab(t)
	var oldLoggedIn bool
	l.op("ins_c", func(i *instance) { oldLoggedIn = i.proc.admin.loggedIn(t.Context()) })
	if !oldLoggedIn {
		t.Fatal("old client has no successful login")
	}
	a := l.asset
	a.Version = "0.72.2"
	l.inject.once("upgrade-stopped-old", func() { l.control("ins_s", protocol.ActionStop) })
	l.inject.once("rollback", func() { l.control("ins_s", protocol.ActionStart) })
	r, e := supervisorUpgrade(t, l.agentUnderTest, upgraded(l.frpc(1, nil), a, 2))
	wantCode(t, e, protocol.ErrRolledBack)
	if !strings.Contains(e.Message, "未能登录 frps") || r.Report.FRPVersion != l.asset.Version || r.Report.AppliedRevision != 1 {
		t.Fatal(r, e)
	}
	l.tunnelWorks("A", l.remoteA)
}
