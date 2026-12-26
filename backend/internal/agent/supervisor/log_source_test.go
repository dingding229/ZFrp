package supervisor

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin/frptest"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

func TestLocalAdminPasswordSurvivesRestartsWithoutGrowingLogSecrets(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	id := "ins_s"
	dir := filepath.Join(l.Dir, "instances", id)
	pwPath := filepath.Join(dir, adminPasswordFile)
	before, err := os.ReadFile(pwPath)
	if err != nil || len(before) < 26 {
		t.Fatal("没有生成长期管理口令", err)
	}
	info, err := os.Stat(pwPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatal("管理口令文件权限不是 0600")
	}
	want := string(before)
	keys := func() []string {
		t.Helper()
		src, err := l.LogSource(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		values, err := src.ReadSecrets(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return values
	}
	baseline := keys()
	for _, secret := range (endpoint{User: localAdminUser, Password: want}).secrets() {
		if !slices.Contains(baseline, secret) {
			t.Fatal("本地口令的脱敏形式未登记")
		}
	}
	assertStable := func() {
		t.Helper()
		if raw, err := os.ReadFile(pwPath); err != nil || string(raw) != want {
			t.Fatal("重启更换了管理口令", err)
		}
		if admin, ok := l.Admin(id); !ok || admin.Password != want {
			t.Fatal("管理/流量接口没有沿用持久口令")
		}
		if got := keys(); !slices.Equal(got, baseline) {
			t.Fatalf("重复启动改变了历史凭据数：%d → %d", len(baseline), len(got))
		}
		if report, err := json.Marshal(l.Reports()); err != nil || strings.Contains(string(report), want) {
			t.Fatal("节点上报包含管理口令", err)
		}
	}
	for range 3 {
		l.control(id, protocol.ActionRestart)
		assertStable()
	}
	l.stop()
	l.agentUnderTest = startAgent(t, l.Dir)
	frptest.Eventually(t, "frps 重启", func() bool { return l.report(id).State == protocol.StateRunning })
	assertStable()
	l.tunnelWorks("A", l.remoteA)
	l.op(id, func(i *instance) {
		// Exercise the same scrubbing path used when process diagnostics are
		// published in status or a node event.
		secrets := i.proc.admin.secrets()
		clean := i.cur.cleaner(secrets...)
		for _, secret := range secrets {
			if strings.Contains(clean("frp 诊断: "+secret), secret) {
				t.Fatal("进程诊断泄露管理口令")
			}
		}
	})
	seq := lastSeq.Add(1)
	if _, err := l.exec("cmd_remove_admin_password", protocol.TypeInstanceRemove, protocol.InstanceRemove{InstanceID: id, Seq: seq}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(pwPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("移除实例没有清除口令", err)
	}
}
