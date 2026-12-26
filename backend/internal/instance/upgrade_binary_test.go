package instance_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin/frptest"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/node/nodetest"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

type upgradeFixtureAssets map[string]protocol.Asset

func (a upgradeFixtureAssets) Resolve(_ context.Context, v, _, _ string) (protocol.Asset, error) {
	if asset, ok := a[v]; ok {
		return asset, nil
	}
	return protocol.Asset{}, apierr.Conflict("asset_unavailable", "test asset not provided")
}
func (a upgradeFixtureAssets) ResolveForCurrent(ctx context.Context, v, os, arch string) (protocol.Asset, error) {
	return a.Resolve(ctx, v, os, arch)
}
func (a upgradeFixtureAssets) ResolveUpgrade(ctx context.Context, _ store.Querier, v, os, arch string) (protocol.Asset, error) {
	return a.Resolve(ctx, v, os, arch)
}

type testRenderer struct{ out instance.Rendered }

func (r testRenderer) Render(context.Context, store.Querier, string) (instance.Rendered, error) {
	return r.out, nil
}

// v0.72.0 is only a starting-version fixture. The production catalog minimum is unchanged.
func priorOfficial(t *testing.T) protocol.Asset {
	t.Helper()
	sum := map[string]string{"amd64": "daf719b32ca2778770bb92955e231a07414d754378b9af328aa2642862479804", "arm64": "02180b857480302fd934e9ddbd50fe2f73229f99062f88756abc6de9df5e95cf"}[runtime.GOARCH]
	if sum == "" || runtime.GOOS != "linux" {
		t.Fatal("official upgrade fixture requires Linux amd64/arm64")
	}
	name := "frp_0.72.0_linux_" + runtime.GOARCH + ".tar.gz"
	return frptest.ServeOfficial(t, protocol.Asset{Version: "0.72.0", FileName: name, SHA256: sum, URL: "https://github.com/fatedier/frp/releases/download/v0.72.0/" + name})
}

func startupFailureAsset(t *testing.T) protocol.Asset {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	script := []byte(`#!/bin/sh
[ "$1" = verify ] && exit 0
exit 42
`)
	for _, name := range []string{"frps", "frpc"} {
		if err := tw.WriteHeader(&tar.Header{Name: "frp/" + name, Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(script))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(script); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(buf.Bytes()) }))
	t.Cleanup(srv.Close)
	sum := sha256.Sum256(buf.Bytes())
	return protocol.Asset{Version: "0.72.3", FileName: "frp-test.tar.gz", SHA256: hex.EncodeToString(sum[:]), URL: srv.URL + "/frp-test.tar.gz"}
}

type upgradeResultObserver struct {
	*node.Module
	failed    chan protocol.Envelope
	committed chan protocol.Envelope
}

func (o upgradeResultObserver) HandleUpgradeResult(h node.UpgradeResultHandler) {
	o.Module.HandleUpgradeResult(func(ctx context.Context, q store.Querier, nodeID string, e protocol.Envelope) (func(), error) {
		notify, err := h(ctx, q, nodeID, e)
		if err != nil {
			if strings.Contains(err.Error(), "test upgrade transaction aborted") {
				select {
				case o.failed <- e:
				default:
				}
			}
			return nil, err
		}
		return func() {
			if notify != nil {
				notify()
			}
			select {
			case o.committed <- e:
			default:
			}
		}, nil
	})
}

func TestE2EO4Upgrade(t *testing.T) {
	bin := os.Getenv("ZFRP_E2E_BINARY")
	if bin == "" {
		t.Skip("设置 ZFRP_E2E_BINARY 运行真实 agent 联调")
	}
	old, target := priorOfficial(t), frptest.Asset(t)
	bad := target
	bad.Version = "0.72.2"
	bad.SHA256 = strings.Repeat("ab", 32)
	failing := startupFailureAsset(t)
	p := nodetest.New(t, nil)
	gateway := upgradeResultObserver{p.Node, make(chan protocol.Envelope, 1), make(chan protocol.Envelope, 1)}
	var connectMu sync.Mutex
	connects := map[string]int{}
	p.Node.OnConnect(func(_ context.Context, nodeID string, _ protocol.Hello) error {
		connectMu.Lock()
		connects[nodeID]++
		connectMu.Unlock()
		return nil
	})
	m := instance.New(instance.Deps{DB: p.DB, Secrets: p.Node.Secrets, Gateway: gateway, Nodes: p.Node, Bus: p.Bus, Log: p.Node.Log})
	m.RegisterAssets(upgradeFixtureAssets{old.Version: old, target.Version: target, bad.Version: bad, failing.Version: failing})
	port, remotePort := frptest.Port(t), frptest.Port(t)
	localPort := frptest.Echo(t, "o4 tunnel")
	makeCfg := func(v obj) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	m.RegisterRenderer(protocol.KindFRPS, testRenderer{instance.Rendered{Config: makeCfg(obj{"bindAddr": "127.0.0.1", "bindPort": port, "proxyBindAddr": "127.0.0.1"}), AuthToken: "upgrade-test-token"}})
	m.RegisterRenderer(protocol.KindFRPC, testRenderer{instance.Rendered{Config: makeCfg(obj{"serverAddr": "127.0.0.1", "serverPort": port, "proxies": []obj{{"name": "test", "type": "tcp", "localIP": "127.0.0.1", "localPort": localPort, "remotePort": remotePort}}}), AuthToken: "upgrade-test-token"}})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); _ = m.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	b := binarySite{t: t, bin: bin}
	dir := t.TempDir()
	// Keep the tunnel server on a different agent: the collector can reconnect
	// to announce a new frps stream, bypassing the timer on a shared connection.
	b.agent(t.TempDir(), p.URL, p.Code("o4-server", ""))
	device := b.agent(dir, p.URL, p.Code("o4-agent", ""))
	online := func(name string) string {
		t.Helper()
		var id string
		frptest.Eventually(t, "real agent advertised upgrade: "+name, func() bool {
			return p.DB.QueryRow("SELECT id FROM nodes WHERE name=? AND capabilities LIKE '%upgrade%'", name).Scan(&id) == nil && p.Node.Online(id)
		})
		return id
	}
	nid, serverID := online("o4-agent"), online("o4-server")
	start := func(nodeID string, kind protocol.Kind) string {
		t.Helper()
		var in instance.Instance
		if err := p.DB.Tx(ctx, func(tx *sql.Tx) error {
			var err error
			in, err = m.Create(ctx, tx, instance.NewInstance{NodeID: nodeID, Name: string(kind), Kind: kind, Version: old.Version})
			if err != nil {
				return err
			}
			return m.RequestDeploy(ctx, tx, in.ID, "test.initial")
		}); err != nil {
			t.Fatal(err)
		}
		frptest.Eventually(t, "initial side running", func() bool {
			r, err := m.Get(ctx, in.ID)
			return err == nil && r.ActualState == "running" && r.Sync.Status == "synced"
		})
		return in.ID
	}
	_ = start(serverID, protocol.KindFRPS)
	iid := start(nid, protocol.KindFRPC)
	tunnel := func() {
		t.Helper()
		frptest.Eventually(t, "real tunnel carrying traffic", func() bool { return frptest.Read(remotePort) == "o4 tunnel" })
	}
	tunnel()
	enqueue := func(v string) string {
		t.Helper()
		var cmd string
		if err := p.DB.Tx(ctx, func(tx *sql.Tx) error { var err error; cmd, err = m.Upgrade(ctx, tx, "upg_test", iid, v); return err }); err != nil {
			t.Fatal(err)
		}
		var ttl int64
		if err := p.DB.QueryRow("SELECT expires_at-created_at FROM node_commands WHERE id=?", cmd).Scan(&ttl); err != nil || ttl != 3600000 {
			t.Fatal(ttl, err)
		}
		return cmd
	}
	status := func(cmd string) (state, code string) {
		t.Helper()
		if err := p.DB.QueryRow("SELECT status,error_code FROM node_commands WHERE id=?", cmd).Scan(&state, &code); err != nil {
			t.Fatal(err)
		}
		return
	}
	wantStatus := func(cmd, state, code string) {
		t.Helper()
		frptest.Eventually(t, "upgrade command "+state+" "+code, func() bool { got, c := status(cmd); return got == state && c == code })
	}
	wantVersion := func(v string) {
		t.Helper()
		r, err := m.Get(ctx, iid)
		if err != nil || r.DesiredVersion != v || r.ActualVersion != v || r.ActualState != "running" {
			t.Fatal(r, err)
		}
	}

	// Force the instance-side write to fail once. The command must remain sent and retry the durable result.
	if _, err := p.DB.Exec(`CREATE TRIGGER force_upgrade_rollback BEFORE UPDATE OF desired_version ON instances
   WHEN NEW.desired_version='0.72.1' BEGIN SELECT RAISE(ABORT,'test upgrade transaction aborted'); END`); err != nil {
		t.Fatal(err)
	}
	cmd := enqueue(target.Version)
	var rejected protocol.Envelope
	select {
	case rejected = <-gateway.failed:
		if rejected.ReplyTo != cmd {
			t.Fatalf("unexpected rejected result for %s, want %s", rejected.ReplyTo, cmd)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("upgrade result did not hit the rollback trigger")
	}
	frptest.Eventually(t, "agent has actually switched but result cannot commit", func() bool {
		r, err := m.Get(ctx, iid)
		state, _ := status(cmd)
		return err == nil && r.ActualVersion == target.Version && r.AppliedRevision == r.LatestRevision && state == "sent" && r.DesiredVersion == old.Version
	})
	if _, err := p.DB.Exec("DROP TRIGGER force_upgrade_rollback"); err != nil {
		t.Fatal(err)
	}
	// Allow one scheduled retry plus time for WebSocket delivery and a local DB commit.
	const deliveryBudget = 5 * time.Second
	retryStart := time.Now()
	select {
	case committed := <-gateway.committed:
		connectMu.Lock()
		connections := connects[nid]
		connectMu.Unlock()
		if committed.ReplyTo != cmd || committed.ID != rejected.ID || connections != 1 {
			t.Fatalf("expected the saved result on the original connection; command=%s result=%s, connections=%d", committed.ReplyTo, committed.ID, connections)
		}
	case <-time.After(node.DefaultCommandResultRetry + deliveryBudget):
		state, code := status(cmd)
		t.Fatalf("saved upgrade result not committed after one retry interval plus delivery budget: %s/%s", state, code)
	}
	if state, code := status(cmd); state != "succeeded" || code != "" {
		t.Fatalf("retry committed with unexpected command state: %s/%s", state, code)
	}
	t.Logf("saved upgrade result committed on the original connection %s after removing the trigger", time.Since(retryStart).Round(time.Millisecond))
	wantVersion(target.Version)
	tunnel()
	wantStatus(enqueue(bad.Version), "failed", string(protocol.ErrChecksumMismatch))
	wantVersion(target.Version)
	tunnel()
	wantStatus(enqueue(failing.Version), "failed", string(protocol.ErrRolledBack))
	wantVersion(target.Version)
	tunnel()
	r, err := m.Get(ctx, iid)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.RequestDeploy(ctx, p.DB, iid, "instance.redeploy"); err != nil {
		t.Fatal(err)
	}
	frptest.Eventually(t, "normal apply does not downgrade after upgrade", func() bool {
		after, e := m.Get(ctx, iid)
		return e == nil && after.AppliedRevision > r.AppliedRevision && after.Sync.Status == "synced" && after.ActualVersion == target.Version
	})
	device.stop(syscall.SIGKILL)
	frptest.Eventually(t, "killed agent disconnected", func() bool { return !p.Node.Online(nid) })
	device = b.agent(dir, p.URL, "")
	frptest.Eventually(t, "same agent reconnects", func() bool { return p.Node.Online(nid) })
	tunnel()
	// The independent frps can carry traffic before the restarted frpc has
	// reported that it is running again; verify the new session's report too.
	frptest.Eventually(t, "restarted agent reports the target version running", func() bool {
		r, err := m.Get(ctx, iid)
		return err == nil && r.ActualState == "running" && r.ActualVersion == target.Version
	})
	wantVersion(target.Version)

	// Expire a command while the same real agent is in the observation window.
	// A competing ordinary redeploy must not switch the successfully upgraded device back.
	late := enqueue(old.Version)
	frptest.Eventually(t, "late candidate in progress", func() bool { state, _ := status(late); return state == "sent" })
	if _, err := p.DB.Exec("UPDATE node_commands SET expires_at=1 WHERE id=?", late); err != nil {
		t.Fatal(err)
	}
	if err := m.RequestDeploy(ctx, p.DB, iid, "instance.redeploy"); err != nil {
		t.Fatal(err)
	}
	wantStatus(late, "expired", "expired")
	frptest.Eventually(t, "fresh report adopted over old-version redeploy", func() bool {
		now, err := m.Get(ctx, iid)
		return err == nil && now.DesiredVersion == old.Version && now.ActualVersion == old.Version && now.Sync.Status == "synced" &&
			p.Count("SELECT COUNT(*) FROM node_events WHERE instance_id=? AND type='instance.upgrade_observed'", iid) == 1
	})
	if n := p.Count(`SELECT COUNT(*) FROM config_revisions WHERE instance_id=? AND revision>(SELECT revision FROM config_revisions WHERE command_id=?) AND frp_version<>?`, iid, late, old.Version); n != 0 {
		t.Fatalf("late success was followed by %d old-version deploy revisions", n)
	}
	tunnel()
	device.stop(syscall.SIGTERM)
	t.Log(fmt.Sprintf("official %s → %s; checksum rejection and boot rollback preserved the real tunnel", old.Version, target.Version))
}
