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

func TestDisabledLogsStayClosedAcrossCredentialChangesAndRestart(t *testing.T) {
	l := newLab(t)
	const id = "ins_s"
	dir := filepath.Join(l.Dir, "instances", id)
	registry := filepath.Join(dir, logSecretsFile)
	if err := os.Chmod(registry, 0644); err != nil {
		t.Fatal(err)
	}
	var latest string
	for rev := 2; rev <= 5; rev++ {
		a := l.frps(int64(rev), nil)
		latest = strings.Repeat(string(rune('a'+rev)), 32)
		a.AuthToken = latest
		a.Digest = protocol.ConfigDigest(a.Kind, a.Asset.Version, a.Config, a.AuthToken)
		if r := l.mustApply(a); r.Report.State != protocol.StateRunning {
			t.Fatal(r.Report.State)
		}
	}
	denied := func() {
		t.Helper()
		_, err := l.LogSource(t.Context(), id)
		var e *protocol.Error
		if !errors.As(err, &e) || e.Code != protocol.ErrLogSecretsUnavailable {
			t.Fatalf("expected closed history, got %v", err)
		}
	}
	denied()
	if _, err := os.Stat(filepath.Join(dir, logDisabledFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(registry, 0600); err != nil {
		t.Fatal(err)
	}
	l.stop()
	l.agentUnderTest = startAgent(t, l.Dir)
	denied()
	frptest.Eventually(t, "frps still running despite unavailable logs", func() bool { return l.report(id).State == protocol.StateRunning })
	// Offline operator recovery discards all logs before explicitly allowing a fresh registry.
	l.stop()
	if err := os.RemoveAll(filepath.Join(dir, "logs")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "logs"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(registry, []string{}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, logDisabledFile)); err != nil {
		t.Fatal(err)
	}
	l.agentUnderTest = startAgent(t, l.Dir)
	src, err := l.LogSource(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	values, err := src.ReadSecrets(t.Context())
	if err != nil || !slices.Contains(values, latest) {
		t.Fatal("new registry did not register active token", err)
	}
}

func TestInvalidAdminPasswordIsRepairedAndBothValuesRedacted(t *testing.T) {
	for _, mode := range []string{"empty", "wrong permissions"} {
		t.Run(mode, func(t *testing.T) {
			l := newLab(t)
			const id = "ins_s"
			path := filepath.Join(l.Dir, "instances", id, adminPasswordFile)
			old, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			input := []byte(nil)
			perm := os.FileMode(0600)
			if mode == "wrong permissions" {
				input = []byte(strings.Repeat("Q", 32))
				perm = 0644
			}
			if err := os.WriteFile(path, input, perm); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, perm); err != nil {
				t.Fatal(err)
			}
			l.control(id, protocol.ActionRestart)
			l.tunnelWorks("A", l.remoteA)
			raw, err := os.ReadFile(path)
			if err != nil || !validAdminPassword(raw) || string(raw) == string(old) || string(raw) == string(input) {
				t.Fatal("password was not regenerated", err)
			}
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatal("wrong mode on repaired credential", err)
			}
			src, err := l.LogSource(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			values, err := src.ReadSecrets(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, password := range []string{string(old), string(input), string(raw)} {
				for _, form := range (endpoint{User: localAdminUser, Password: password}).secrets() {
					if !slices.Contains(values, form) {
						t.Fatal("credential form is not registered for masking")
					}
				}
			}
		})
	}
}
