package supervisor

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin/frptest"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

const unknownID = "ins_unknown"
const savedLog = "不得删除的日志"

func graveWithDirectory(t *testing.T, stage removalStage, present bool, raw string) (dir string, grave tombstone) {
	t.Helper()
	dir = t.TempDir()
	grave = tombstone{Stage: stage, Seq: lastSeq.Add(1), Revision: 1, CommandID: "cmd_old", Kind: protocol.KindFRPS}
	if err := writeJSON(filepath.Join(dir, "tombstones.json"), map[string]tombstone{unknownID: grave}); err != nil {
		t.Fatal(err)
	}
	if present {
		inst := filepath.Join(dir, "instances", unknownID)
		if err := os.MkdirAll(filepath.Join(inst, "logs"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(inst, "logs", "old.log"), []byte(savedLog), 0o600); err != nil {
			t.Fatal(err)
		}
		if raw != "" {
			if err := os.WriteFile(filepath.Join(inst, "state.json"), []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	return dir, grave
}

func assertSavedLog(t *testing.T, dir string) {
	t.Helper()
	log, err := os.ReadFile(filepath.Join(dir, "logs", "old.log"))
	if err != nil || string(log) != savedLog {
		t.Fatalf("旧实例目录没有完整保留: %q, %v", log, err)
	}
}

func TestStartupKeepsUnknownDirectories(t *testing.T) {
	t.Parallel()
	for name, raw := range map[string]string{
		"missing": "", "empty-object": `{}`, "null-object": `null`, "invalid-json": `{bad`,
		"null-seq": `{"highest_seq":null}`, "negative-seq": `{"highest_seq":-1}`,
	} {
		for _, stage := range []removalStage{stageRemoving, stageDone} {
			t.Run(name+"/"+string(stage), func(t *testing.T) {
				dir, grave := graveWithDirectory(t, stage, true, raw)
				a := startAgent(t, dir)
				if r := a.report(unknownID); r.State != protocol.StateFailed || r.LastError != unknownSequence || r.HighestSeq != grave.Seq {
					t.Fatalf("应上报序号未知的故障: %+v", r)
				}
				if _, ok := a.Admin(unknownID); ok || a.instances[unknownID] != nil {
					t.Fatal("未知目录不能启动")
				}
				assertSavedLog(t, filepath.Join(a.root(), unknownID))
				if got := a.grave(unknownID); got != grave {
					t.Fatalf("墓碑已改变: %+v", got)
				}
			})
		}
	}
	for _, tc := range []struct {
		name    string
		present bool
		raw     string
	}{
		{"absent-directory", false, ""},
		{"known-older-directory", true, `{"highest_seq":0}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, grave := graveWithDirectory(t, stageRemoving, tc.present, tc.raw)
			a := startAgent(t, dir)
			grave.Stage = stageDone
			if got := a.grave(unknownID); got != grave || a.report(unknownID).InstanceID != "" {
				t.Fatalf("应完成移除且不再上报: %+v", got)
			}
			if _, err := os.Lstat(filepath.Join(a.root(), unknownID)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("活动目录尚未清理: %v", err)
			}
		})
	}
}

func TestUnknownDirectoryTakeover(t *testing.T) {
	t.Parallel()
	t.Run("apply", func(t *testing.T) {
		dir, grave := graveWithDirectory(t, stageDone, true, `{}`)
		a := startAgent(t, dir)
		asset, port := frptest.Asset(t), frptest.Port(t)
		apply := command(unknownID, protocol.KindFRPS, 2, asset, obj{"bindAddr": "127.0.0.1", "bindPort": port})
		old := apply
		old.Seq = grave.Seq
		_, e := a.exec("cmd_old_apply", protocol.TypeInstanceApply, old)
		wantCode(t, e, protocol.ErrStaleRevision)
		_, e = a.exec(grave.CommandID, protocol.TypeInstanceRemove, protocol.InstanceRemove{InstanceID: unknownID, Seq: grave.Seq})
		wantCode(t, e, protocol.ErrStaleRevision)
		for _, action := range []protocol.ControlAction{protocol.ActionStart, protocol.ActionStop, protocol.ActionRestart} {
			_, e = a.exec("cmd_control", protocol.TypeInstanceControl, protocol.InstanceControl{InstanceID: unknownID, Seq: grave.Seq, Action: action})
			wantCode(t, e, protocol.ErrStaleRevision)
			_, e = a.exec("cmd_control", protocol.TypeInstanceControl, protocol.InstanceControl{InstanceID: unknownID, Seq: apply.Seq, Action: action})
			wantCode(t, e, protocol.ErrInternal)
			if !strings.Contains(e.Message, unknownSequence) {
				t.Fatalf("启停拒绝原因不明确: %v", e)
			}
		}
		assertSavedLog(t, filepath.Join(a.root(), unknownID))
		q := filepath.Join(a.root(), quarantinePrefix+unknownID)
		if err := os.Mkdir(q, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(q, "older"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if r := a.mustApply(apply).Report; r.State != protocol.StateRunning || r.AppliedRevision != 2 || !open(port) {
			t.Fatalf("新修订未接管: %+v", r)
		}
		assertSavedLog(t, q)
		if _, err := os.Lstat(filepath.Join(q, "older")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("没有替换较早的隔离目录: %v", err)
		}
	})
	t.Run("remove", func(t *testing.T) {
		dir, grave := graveWithDirectory(t, stageRemoving, true, `null`)
		a := startAgent(t, dir)
		seq := grave.Seq + 1
		for range 2 {
			if _, e := a.exec("cmd_new", protocol.TypeInstanceRemove, protocol.InstanceRemove{InstanceID: unknownID, Seq: seq}); e != nil {
				t.Fatal(e)
			}
		}
		if tmb := a.grave(unknownID); tmb.Stage != stageDone || tmb.Seq != seq || a.report(unknownID).InstanceID != "" {
			t.Fatalf("新移除未完成: %+v", tmb)
		}
		assertQuarantineGone(t, a.root())
	})
}

func TestInterruptedUnknownDirectoryTakeover(t *testing.T) {
	t.Parallel()
	for _, point := range []string{"quarantined", "create-staged"} {
		t.Run("apply/"+point, func(t *testing.T) {
			dir, prior := graveWithDirectory(t, stageRemoving, true, `{}`)
			prior.CleanQuarantine = true // 新 apply 产生的隔离目录不受旧移除授权。
			if err := writeJSON(filepath.Join(dir, "tombstones.json"), map[string]tombstone{unknownID: prior}); err != nil {
				t.Fatal(err)
			}
			c := command(unknownID, protocol.KindFRPS, 2, frptest.Asset(t), obj{"bindAddr": "127.0.0.1", "bindPort": frptest.Port(t)})
			runUntilKilled(t, dir, point, planned("cmd_new", protocol.TypeInstanceApply, c))
			a := startAgent(t, dir)
			if r := a.report(unknownID); r.InstanceID != "" {
				t.Fatalf("重启不应加载隔离目录或半成品: %+v", r)
			}
			q := filepath.Join(a.root(), quarantinePrefix+unknownID)
			assertSavedLog(t, q)
			if _, e := a.exec("cmd_new", protocol.TypeInstanceApply, c); e != nil {
				t.Fatal(e)
			}
			assertSavedLog(t, q)
		})
	}
	t.Run("remove/quarantined", func(t *testing.T) {
		dir, grave := graveWithDirectory(t, stageRemoving, true, `{}`)
		c := protocol.InstanceRemove{InstanceID: unknownID, Seq: grave.Seq + 1}
		runUntilKilled(t, dir, "quarantined", planned("cmd_new", protocol.TypeInstanceRemove, c))
		a := startAgent(t, dir)
		assertSavedLog(t, filepath.Join(a.root(), quarantinePrefix+unknownID))
		if _, e := a.exec("cmd_new", protocol.TypeInstanceRemove, c); e != nil {
			t.Fatal(e)
		}
		if tmb := a.grave(unknownID); tmb.Stage != stageDone || tmb.Seq != c.Seq {
			t.Fatalf("重发后应完成移除: %+v", tmb)
		}
		assertQuarantineGone(t, a.root())
	})
	t.Run("remove/buried", func(t *testing.T) {
		dir, grave := graveWithDirectory(t, stageRemoving, true, `{}`)
		c := protocol.InstanceRemove{InstanceID: unknownID, Seq: grave.Seq + 1}
		runUntilKilled(t, dir, "buried", planned("cmd_new", protocol.TypeInstanceRemove, c))
		q := filepath.Join(dir, "instances", quarantinePrefix+unknownID)
		assertSavedLog(t, q)
		a := startAgent(t, dir)
		assertQuarantineGone(t, a.root())
		if got := a.grave(unknownID); got.Stage != stageDone || got.Seq != c.Seq || got.CleanQuarantine {
			t.Fatalf("重启应补完移除: %+v", got)
		}
		// 模拟后来一次接管留下的隔离目录，再重放早已完成的移除。
		if err := os.MkdirAll(filepath.Join(q, "logs"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(q, "logs", "old.log"), []byte(savedLog), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, e := a.exec("cmd_new", protocol.TypeInstanceRemove, c); e != nil {
			t.Fatal(e)
		}
		assertSavedLog(t, q)
	})
}

func assertQuarantineGone(t *testing.T, root string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(root, quarantinePrefix+unknownID)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("移除成功后不能遗留隔离目录: %v", err)
	}
}

func TestUnknownDirectoryWithoutTombstone(t *testing.T) {
	t.Parallel()
	dir, _ := graveWithDirectory(t, stageDone, true, "")
	if err := os.Remove(filepath.Join(dir, "tombstones.json")); err != nil {
		t.Fatal(err)
	}
	a := startAgent(t, dir)
	if r := a.report(unknownID); r.State != protocol.StateFailed || r.LastError != unknownSequence {
		t.Fatalf("没有墓碑也应上报故障: %+v", r)
	}
	assertSavedLog(t, filepath.Join(a.root(), unknownID))
	c := command(unknownID, protocol.KindFRPS, 1, frptest.Asset(t), obj{"bindAddr": "127.0.0.1", "bindPort": frptest.Port(t)})
	a.mustApply(c)
	assertSavedLog(t, filepath.Join(a.root(), quarantinePrefix+unknownID))
}

func TestNullTombstones(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tombstones.json"), []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := startAgent(t, dir)
	c := protocol.InstanceRemove{InstanceID: unknownID, Seq: 1}
	if _, e := a.exec("cmd_remove", protocol.TypeInstanceRemove, c); e != nil {
		t.Fatal(e)
	}
	if g := a.grave(unknownID); g.Stage != stageDone || g.Seq != c.Seq {
		t.Fatalf("没有留下已完成的墓碑: %+v", g)
	}
}
