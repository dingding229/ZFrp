package main

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	p "github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

func TestGrowthRejectsSparseAndSteadyIncrease(t *testing.T) {
	rows := make([]map[string]uint64, 1380)
	for i := range rows {
		rows[i] = map[string]uint64{"metric": uint64(i / 230)}
	}
	if sustainedGrowth(rows, "metric", 5) {
		t.Fatal("rise within tolerance counted as a leak")
	}
	if !sustainedGrowth(rows, "metric", 3) {
		t.Fatal("sustained rise missed")
	}
	if !sustainedGrowth(rows[:1300], "metric", 5) {
		t.Fatal("incomplete sample set passed")
	}
	for i := range rows {
		rows[i]["metric"] = 1
		if i >= 460 && i < 690 {
			rows[i]["metric"] = 1000
		}
	}
	if sustainedGrowth(rows, "metric", 3) {
		t.Fatal("transient peak counted as a leak")
	}
}

func TestGrowthRejectsStairStepsForEveryTrackedMetric(t *testing.T) {
	for _, tc := range []struct {
		key             string
		unit, tolerance uint64
	}{
		{"rss_bytes", 1 << 20, 8 << 20}, {"live_heap_bytes", 1 << 20, 4 << 20}, {"goroutines", 1, 5}, {"fds", 1, 5},
	} {
		t.Run(tc.key, func(t *testing.T) {
			rows := make([]map[string]uint64, 1380)
			steps := []uint64{100, 100, 110, 110, 120, 120}
			for i := range rows {
				rows[i] = map[string]uint64{tc.key: steps[i/230] * tc.unit}
			}
			if !sustainedGrowth(rows, tc.key, tc.tolerance) {
				t.Fatal("flat windows masked cumulative growth")
			}
			for i := range rows {
				rows[i][tc.key] = 100 * tc.unit
			}
			rows[len(rows)-1][tc.key] = 200 * tc.unit
			if sustainedGrowth(rows, tc.key, tc.tolerance) {
				t.Fatal("one terminal spike changed the tail median")
			}
		})
	}
}

func TestSimulatorApplyRetryDoesNotExecuteTwice(t *testing.T) {
	s := simulator{instances: map[string]p.InstanceReport{}, results: map[string]p.Envelope{}}
	cfg := p.InstanceApply{InstanceID: "load-i", Kind: p.KindFRPC, Revision: 1, Seq: 1, DesiredState: p.DesiredRunning, Asset: p.Asset{Version: "0.72.1"}, Config: `{"proxies":[{"name":"load-t","type":"tcp","remotePort":20000}]}`, AuthToken: "test-only"}
	cfg.Digest = p.ConfigDigest(cfg.Kind, cfg.Asset.Version, cfg.Config, cfg.AuthToken)
	command, err := p.NewEnvelope("test-command", p.TypeInstanceApply, "", cfg)
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.command(command, nil)
	if err != nil || first.Error != nil {
		t.Fatalf("first apply: %v, %v", err, first.Error)
	}
	second, err := s.command(command, nil)
	if err != nil || second.ID != first.ID || s.applies.Load() != 1 {
		t.Fatalf("duplicate command executed: %v, %v", second.ID, err)
	}
	v, err := p.Decode[p.ApplyResult](first)
	if err != nil || v.Report.State != p.StateRunning || len(v.Report.Proxies) != 1 || v.Report.Proxies[0].Name != "load-t" {
		t.Fatalf("bad report: %+v, %v", v, err)
	}
}

func TestHistoryRequiresOfflineDataLock(t *testing.T) {
	dir := t.TempDir()
	panelLock, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err = syscall.Flock(int(panelLock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		panelLock.Close()
		t.Fatal(err)
	}
	blocked, err := lockForSeed(dir)
	if blocked != nil {
		blocked.Close()
	}
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		panelLock.Close()
		t.Fatalf("history could write into a live panel database: %v", err)
	}
	if err = panelLock.Close(); err != nil {
		t.Fatal(err)
	}
	held, err := lockForSeed(dir)
	if err != nil {
		t.Fatal(err)
	}
	held.Close()
}
