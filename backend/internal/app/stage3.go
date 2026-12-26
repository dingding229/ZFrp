package app

import (
	"context"
	"fmt"
	"io"

	"github.com/dingding229/ZFrp/backend/internal/alert"
	"github.com/dingding229/ZFrp/backend/internal/backup"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/overview"
	"github.com/dingding229/ZFrp/backend/internal/release"
)

func restoreHooks() (backup.RestoreHooks, error) {
	h := backup.RestoreHooks{Instance: instance.ResetAfterRestore, Release: release.ResetAfterRestore, Alert: alert.ResetAfterRestore}
	return h, validateRestoreHooks(h)
}

func validateRestoreHooks(h backup.RestoreHooks) error {
	for _, entry := range []struct {
		name string
		hook backup.RestoreHook
	}{{"instance", h.Instance}, {"release", h.Release}, {"alert", h.Alert}} {
		if entry.hook == nil {
			return fmt.Errorf("未配置恢复后处理: %s", entry.name)
		}
	}
	return nil
}

// RestoreOffline runs the same post-restore hooks as the online endpoint.
func RestoreOffline(ctx context.Context, dataDir, archive string, passphrase io.Reader) error {
	hooks, err := restoreHooks()
	if err != nil {
		return err
	}
	return backup.RestoreOffline(ctx, dataDir, archive, passphrase, hooks)
}

func mapSource[A, B any](read func(context.Context) ([]A, error), convert func(A) B) func(context.Context) ([]B, error) {
	return func(ctx context.Context) ([]B, error) {
		rows, err := read(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]B, len(rows))
		for i, row := range rows {
			out[i] = convert(row)
		}
		return out, nil
	}
}

func deploymentAlert(v instance.DeploymentStatus) alert.DeploymentRef {
	return alert.DeploymentRef{InstanceID: v.InstanceID, Name: v.Name, State: string(v.State), At: v.At}
}

func upgradeAlert(v release.UpgradeOutcome) alert.Outcome {
	return alert.Outcome{ID: v.ID, InstanceID: v.InstanceID, Name: v.Name, Status: v.Status, FinishedAt: v.FinishedAt}
}

func backupAlertSource(read func(context.Context) (*backup.Outcome, error)) func(context.Context) ([]alert.Outcome, error) {
	return func(ctx context.Context) ([]alert.Outcome, error) {
		v, err := read(ctx)
		if err != nil || v == nil {
			return nil, err
		}
		return []alert.Outcome{{ID: v.ID, Status: v.Status, Sequence: v.Sequence, FinishedAt: v.FinishedAt}}, nil
	}
}

func overviewEvents(read func(context.Context, int) ([]node.Event, error)) func(context.Context, int) ([]overview.Event, error) {
	return func(ctx context.Context, limit int) ([]overview.Event, error) {
		rows, err := read(ctx, limit)
		if err != nil {
			return nil, err
		}
		out := make([]overview.Event, len(rows))
		for i, v := range rows {
			out[i] = overview.Event(v)
		}
		return out, nil
	}
}
