package app

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/alert"
	"github.com/dingding229/ZFrp/backend/internal/backup"
	"github.com/dingding229/ZFrp/backend/internal/config"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/logs"
	"github.com/dingding229/ZFrp/backend/internal/overview"
	"github.com/dingding229/ZFrp/backend/internal/realtime"
	"github.com/dingding229/ZFrp/backend/internal/release"
	"github.com/dingding229/ZFrp/backend/internal/stats"
	"github.com/dingding229/ZFrp/backend/internal/store"
	"github.com/dingding229/ZFrp/backend/internal/version"
)

func TestStage3Assembly(t *testing.T) {
	h, err := restoreHooks()
	mustW3(t, err)
	for name, miss := range map[string]func(*backup.RestoreHooks){
		"instance": func(h *backup.RestoreHooks) { h.Instance = nil },
		"release":  func(h *backup.RestoreHooks) { h.Release = nil },
		"alert":    func(h *backup.RestoreHooks) { h.Alert = nil },
	} {
		t.Run(name, func(t *testing.T) {
			broken := h
			miss(&broken)
			if _, _, _, err := build(config.Server{}, slog.New(slog.DiscardHandler), nil, nil, time.Time{}, broken, func() {}); err == nil {
				t.Fatal("accepted missing restore callback")
			}
		})
	}
	ctx := t.Context()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "zfrp.db"))
	mustW3(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Migrate(ctx)
	mustW3(t, err)
	admin, agent, modules, err := build(config.Server{}, slog.New(slog.DiscardHandler), db, nil, time.Now(), h, func() {})
	mustW3(t, err)
	var a *alert.Module
	var b *backup.Module
	var l *logs.Module
	var rt *realtime.Module
	var o *overview.Module
	var r *release.Module
	var s *stats.Module
	var i *instance.Module
	for _, m := range modules {
		switch v := m.(type) {
		case *alert.Module:
			a = v
		case *backup.Module:
			b = v
		case *instance.Module:
			i = v
		case *logs.Module:
			l = v
		case *overview.Module:
			o = v
		case *realtime.Module:
			rt = v
		case *release.Module:
			r = v
		case *stats.Module:
			s = v
		}
	}
	if o == nil || a == nil || b == nil || i == nil || r == nil || l == nil || rt == nil || s == nil {
		t.Fatal("missing production module")
	}
	if o.Schema != db || o.Location == nil || o.StartedAt.IsZero() || o.Events == nil || o.Alerts != a || o.Stats != s {
		t.Fatal("incomplete overview wiring")
	}
	if any(b.SensitiveOperationConfirmer) != any(admin) || b.Restart == nil || b.RestoreHooks.Instance == nil || b.RestoreHooks.Release == nil || b.RestoreHooks.Alert == nil {
		t.Fatal("incomplete restore wiring")
	}
	guard, ok := agent.(agentAvailability)
	if !ok || guard.initialized == nil || guard.restoring == nil {
		t.Fatal("incomplete agent availability wiring")
	}
	if l.Instances != i || any(l.Gateway) != any(guard.AgentAuthenticator) || rt.Logs != l || any(rt.Sessions) != any(admin) || a.Bus != rt.Bus {
		t.Fatal("incomplete realtime wiring")
	}
	if a.Stats != s || a.Settings == nil || a.Orphans == nil || a.Deployments == nil || a.Upgrades == nil || a.Backups == nil || any(s.Warnings) != any(guard.AgentAuthenticator) || any(s.Connections) != any(guard.AgentAuthenticator) {
		t.Fatal("incomplete source wiring")
	}
	if _, err := s.Location(ctx); err != nil {
		t.Fatalf("statistics calendar is unavailable: %v", err)
	}
	if r.Upgrades != i || r.Baseline == nil {
		t.Fatal("incomplete release wiring")
	}
	if asset, err := r.Resolve(ctx, version.BaselineFRP, "linux", "amd64"); err != nil || len(asset.SHA256) != 64 {
		t.Fatalf("baseline not resolved: %+v %v", asset, err)
	}
	if err := r.Upgrades.CheckUpgrade(ctx); err != nil {
		t.Fatalf("configured device upgrade is unavailable: %v", err)
	}
	mustW3(t, db.Close())
	for _, check := range []func() error{
		func() error { _, err := a.Orphans(ctx); return err },
		func() error { _, err := a.Deployments(ctx); return err },
		func() error { _, err := a.Upgrades(ctx); return err },
		func() error { _, err := a.Backups(ctx); return err },
	} {
		if check() == nil {
			t.Fatal("closed database was mistaken for an empty snapshot")
		}
	}
}

func TestAlertSourceMappings(t *testing.T) {
	ctx := t.Context()
	at := time.Unix(123, 0).UTC()
	fail := errors.New("source unavailable")
	for _, err := range []error{nil, fail} {
		source := backupAlertSource(func(context.Context) (*backup.Outcome, error) {
			return &backup.Outcome{ID: "bak_test", Status: "failed", FinishedAt: at, Sequence: 42}, err
		})
		got, readErr := source(ctx)
		if readErr != err || err != nil && got != nil {
			t.Fatalf("provider error not propagated: %v, %v", got, readErr)
		}
		if err == nil && (len(got) != 1 || got[0] != (alert.Outcome{ID: "bak_test", Status: "failed", FinishedAt: at, Sequence: 42})) {
			t.Fatalf("incorrect backup outcome: %+v", got)
		}
	}
	got, err := backupAlertSource(func(context.Context) (*backup.Outcome, error) { return nil, nil })(ctx)
	if err != nil || len(got) != 0 {
		t.Fatalf("missing outcome should be empty: %v, %v", got, err)
	}
	if v := deploymentAlert(instance.DeploymentStatus{InstanceID: "ins_test", Name: "frp", State: instance.DeploymentPending, At: at}); v != (alert.DeploymentRef{InstanceID: "ins_test", Name: "frp", State: "pending", At: at}) {
		t.Fatalf("pending deployment was not preserved: %+v", v)
	}
	if v := upgradeAlert(release.UpgradeOutcome{ID: "job_test", InstanceID: "ins_test", Name: "frp", Status: "rolled_back", FinishedAt: at}); v != (alert.Outcome{ID: "job_test", InstanceID: "ins_test", Name: "frp", Status: "rolled_back", FinishedAt: at}) {
		t.Fatalf("upgrade outcome was not preserved: %+v", v)
	}
}

func mustW3(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
