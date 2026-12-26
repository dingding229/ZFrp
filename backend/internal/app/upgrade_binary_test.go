package app

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"
	"github.com/dingding229/ZFrp/backend/internal/agent/frpbin/frptest"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/config"
	"github.com/dingding229/ZFrp/backend/internal/store"
	"github.com/dingding229/ZFrp/backend/internal/version"
)

func upgradeFixtureArchive(t *testing.T) []byte {
	t.Helper()
	// v0.72.0 predates the production minimum. Serve its unmodified official bytes
	// via a test-only catalogue alias; the other target is the real built-in v0.72.1.
	sum := map[string]string{"amd64": "daf719b32ca2778770bb92955e231a07414d754378b9af328aa2642862479804", "arm64": "02180b857480302fd934e9ddbd50fe2f73229f99062f88756abc6de9df5e95cf"}[runtime.GOARCH]
	if runtime.GOOS != "linux" || sum == "" {
		t.Fatal("official upgrade fixture requires Linux amd64/arm64")
	}
	file := "frp_0.72.0_linux_" + runtime.GOARCH + ".tar.gz"
	url := "https://github.com/fatedier/frp/releases/download/v0.72.0/" + file
	archive := frptest.ServeOfficial(t, protocol.Asset{Version: "0.72.0", FileName: file, URL: url, SHA256: sum})
	res, err := http.Get(archive.URL)
	mustW3(t, err)
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal(res.Status)
	}
	raw, err := io.ReadAll(res.Body)
	mustW3(t, err)
	return raw
}

func failureFixtureArchive(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	script := []byte(`#!/bin/sh
if [ "$1" = verify ]; then exit 0; fi
exit 42
`)
	for _, name := range []string{"frps", "frpc"} {
		mustW3(t, tw.WriteHeader(&tar.Header{Name: "fixture/" + name, Typeflag: tar.TypeReg, Size: int64(len(script)), Mode: 0755}))
		_, err := tw.Write(script)
		mustW3(t, err)
	}
	mustW3(t, tw.Close())
	mustW3(t, gz.Close())
	return b.Bytes()
}

// TestE2EO4PanelUpgrade goes through the production CLI, the upgrade POST,
// websocket publication, persistent device commands, and a real HTTP tunnel.
func TestE2EO4PanelUpgrade(t *testing.T) {
	s := binaryW3(t)
	official := upgradeFixtureArchive(t)
	broken := failureFixtureArchive(t)
	panel := s.panel()
	s.setupAccount()
	v := s.provision(rand.Text(), false)
	s.synced(v.frpcID, 0) // Traffic can work before the panel commits the new tunnel revision.
	db, err := store.Open(t.Context(), (config.Server{DataDir: s.dir}).DatabasePath())
	mustW3(t, err)
	t.Cleanup(func() { _ = db.Close() })
	const alias = "0.72.2-o4fixture"
	const failure = "0.72.3-o4fixture"
	const delayed = "0.72.4-o4fixture"
	file := func(ver string) string { return fmt.Sprintf("frp_%s_linux_%s.tar.gz", ver, runtime.GOARCH) }
	fixtures := map[string][]byte{file(alias): official, file(failure): broken, file(delayed): official}
	execSQL := func(query string, args ...any) {
		t.Helper()
		_, err := db.ExecContext(t.Context(), query, args...)
		mustW3(t, err)
	}
	for ver, raw := range map[string][]byte{alias: official, failure: broken, delayed: official} {
		execSQL("INSERT INTO frp_releases(version,support,prerelease,fetched_at) VALUES(?,'untested',1,0)", ver)
		execSQL("INSERT INTO frp_release_assets(version,os,arch,file_name,sha256) VALUES(?,'linux',?,?,?)", ver, runtime.GOARCH, file(ver), fmt.Sprintf("%x", sha256.Sum256(raw)))
	}
	entered, permit := make(chan struct{}), make(chan struct{})
	allow := sync.OnceFunc(func() { close(permit) })
	gotDownload := sync.OnceFunc(func() { close(entered) })
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := filepath.Base(r.URL.Path)
		if base == file(delayed) {
			gotDownload()
			select {
			case <-permit:
			case <-r.Context().Done():
				return
			}
		}
		raw, ok := fixtures[base]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(raw)
	}))
	t.Cleanup(mirror.Close)
	t.Cleanup(allow)
	s.call("PATCH", "/settings", obj{"frp_download_mirror": mirror.URL}, 200)
	s.call("POST", "/alert-rules", obj{"name": "upgrade-brief-start", "type": "instance_down", "channel_ids": []string{}, "for_seconds": 60}, 201)
	s.call("POST", "/alert-rules", obj{"name": "upgrade-brief-offline", "type": "node_offline", "channel_ids": []string{}, "for_seconds": 60}, 201)
	ws := s.websocket()
	s.expectWS(ws, "ready", "", "")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	mustW3(t, wsjson.Write(ctx, ws, obj{"type": "subscribe", "topics": []string{"upgrade.changed"}}))
	cancel()
	create := func(ver string) string {
		t.Helper()
		return s.call("POST", "/upgrades", obj{"version": ver, "instance_ids": []string{v.frpcID}, "allow_untested": true}, 202)["id"].(string)
	}
	runStage := func(job string) string {
		var state string
		_ = db.QueryRow("SELECT status FROM upgrade_item_runs WHERE job_id=?", job).Scan(&state)
		return state
	}
	terminal := func(job, status, item, code string) {
		t.Helper()
		var j, st, c string
		var err error
		for end := time.Now().Add(45 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
			err = db.QueryRow("SELECT j.status,u.status,u.error_code FROM upgrade_jobs j JOIN upgrade_item_runs u ON u.job_id=j.id WHERE j.id=?", job).Scan(&j, &st, &c)
			if err == nil && j == status && st == item && c == code {
				return
			}
			if err == nil && (j == "succeeded" || j == "failed" || j == "partial") {
				break
			}
		}
		t.Fatalf("upgrade %s: expected %s/%s/%s, got %s/%s/%s (%v); detail: %v", job, status, item, code, j, st, c, err, s.call("GET", "/upgrades/"+job, nil, 200))
	}
	versions := func(ver string) {
		t.Helper()
		frptest.Eventually(t, "actual and desired version "+ver, func() bool {
			st, raw := s.api("GET", "/instances/"+v.frpcID, nil)
			var view obj
			return st == 200 && json.Unmarshal(raw, &view) == nil && view["version"] == ver && view["desired_version"] == ver && view["state"] == "running"
		})
		s.traffic(v.trafficURL)
	}
	job := create(alias)
	terminal(job, "succeeded", "succeeded", "")
	s.expectWS(ws, "event", "upgrade.changed", job)
	mustW3(t, ws.CloseNow())
	versions(alias)
	terminal(create(failure), "failed", "rolled_back", "rolled_back")
	versions(alias)

	job = create(version.BaselineFRP)
	frptest.Eventually(t, "candidate entered health observation", func() bool { return runStage(job) == "checking" })
	v.device.once.Do(func() {
		mustW3(t, v.device.cmd.Process.Kill())
		if err := <-v.device.done; err == nil || !strings.Contains(err.Error(), "killed") {
			t.Fatal(err)
		}
	})
	s.online(v.client.NodeID, false)
	v.device = s.launchAgent(v.frpcDir, "")
	terminal(job, "failed", "rolled_back", "interrupted")
	versions(alias)

	job = create(version.BaselineFRP)
	frptest.Eventually(t, "upgrade in flight before panel stops", func() bool { return runStage(job) == "checking" })
	panel.stop(t)
	if runStage(job) != "checking" {
		t.Fatal("agent result reached the panel before shutdown")
	}
	frptest.Eventually(t, "agent commits target without panel", func() bool {
		raw, err := os.ReadFile(filepath.Join(v.frpcDir, "instances", v.frpcID, "state.json"))
		var state struct {
			Version   string
			Switching json.RawMessage
		}
		return err == nil && json.Unmarshal(raw, &state) == nil && state.Version == version.BaselineFRP && len(state.Switching) == 0
	})
	s.traffic(v.trafficURL)
	panel = s.panel()
	defer panel.stop(t)
	terminal(job, "succeeded", "succeeded", "")
	versions(version.BaselineFRP)

	job = create(delayed)
	select {
	case <-entered:
	case <-time.After(15 * time.Second):
		t.Fatal("agent did not start gated download")
	}
	s.call("POST", "/instances/"+v.frpcID+"/control", obj{"action": "restart"}, 202)
	var ctr string
	mustW3(t, db.QueryRow("SELECT control_command_id FROM instances WHERE id=?", v.frpcID).Scan(&ctr))
	cmdStatus := func() string {
		var st string
		_ = db.QueryRow("SELECT status FROM node_commands WHERE id=?", ctr).Scan(&st)
		return st
	}
	time.Sleep(250 * time.Millisecond)
	if cmdStatus() != "pending" {
		t.Fatal("control overtook the active upgrade", cmdStatus())
	}
	execSQL("UPDATE node_commands SET expires_at=1 WHERE id=(SELECT command_id FROM upgrade_item_runs WHERE job_id=?)", job)
	// Wake the gateway and prove it sends a previously blocked command before the agent can finish downloading.
	s.call("POST", "/instances/"+v.frpcID+"/control", obj{"action": "restart"}, 202)
	frptest.Eventually(t, "gateway releases next command at expiry before upgrade result", func() bool { return cmdStatus() == "sent" })
	// A queued ordinary redeploy must use the ultimately confirmed version.
	s.call("POST", "/instances/"+v.frpcID+"/redeploy", nil, 202)
	// Agent still owns the in-flight command; its result after expiry must not turn the job back into success.
	allow()
	terminal(job, "failed", "failed", "expired")
	frptest.Eventually(t, "queued restart is released after expiry", func() bool { return cmdStatus() == "succeeded" })
	versions(delayed)
	alerts := s.call("GET", "/alert-events", nil, 200)
	if alerts["total"] != float64(0) {
		t.Fatal("short upgrade interruptions should not trigger the configured instance-down rule", alerts)
	}
}
