package release

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/id"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/settings"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

func fixtureBaseline(v, os, arch string) (protocol.Asset, bool) {
	if v != minimumFRP || os != "linux" || arch != "amd64" {
		return protocol.Asset{}, false
	}
	name := archiveName(v, arch)
	return protocol.Asset{Version: v, FileName: name, URL: downloadURL(v, name), SHA256: sampleSum}, true
}

func reasonOf(r releaseResponse) string {
	if r.ErrorReason == nil {
		return ""
	}
	return *r.ErrorReason
}

func readCatalog(t *testing.T, m *Module) releaseResponse {
	t.Helper()
	w := httptest.NewRecorder()
	if err := m.listReleases(w, httptest.NewRequest("GET", "/frp-releases", nil)); err != nil {
		t.Fatal(err)
	}
	var out releaseResponse
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

type testAudit struct{ fail bool }

func (a *testAudit) Record(ctx context.Context, q store.Querier, e auth.AuditEntry) error {
	if _, err := q.ExecContext(ctx, `INSERT INTO audit_logs(id,actor,action,target_type,target_id,result,created_at) VALUES(?,?,?,?,?,'success',1)`, id.New("audit"), e.Actor, e.Action, e.TargetType, e.TargetID); err != nil {
		return err
	}
	if a.fail {
		return errors.New("simulated audit failure")
	}
	return nil
}

func count(t *testing.T, db *store.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(t.Context(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func mockResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Header: http.Header{}}
}

func mockRelease(v, digest string) string {
	return fmt.Sprintf(`{"tag_name":"v%s","published_at":"2026-12-01T00:00:00Z","assets":[{"name":%q},{"name":%q,"digest":%q}]}`,
		v, checksumName, archiveName(v, "amd64"), digest)
}

func checksum(v, sum string) string { return sum + "  " + archiveName(v, "amd64") + "\n" }

func TestOfficialDigestChangeQuarantinesWithoutOverwriting(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "quarantine.db"))
	bus := events.NewBus()
	sub := bus.Subscribe(4)
	defer sub.Close()
	m := New(Deps{DB: db, Baseline: fixtureBaseline, Audit: &testAudit{}, Bus: bus})
	current := sampleSum
	var refreshUnavailable bool
	changed := strings.Repeat("fe", 32)
	baseSum := sampleSum
	m.upstream.Transport = mockTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case releasePage:
			if refreshUnavailable {
				return mockResponse(503, ""), nil
			}
			return mockResponse(200, "["+mockRelease(minimumFRP, "sha256:"+baseSum)+","+mockRelease("0.73.0", "sha256:"+current)+"]"), nil
		case downloadURL(minimumFRP, checksumName):
			return mockResponse(200, checksum(minimumFRP, baseSum)), nil
		case downloadURL("0.73.0", checksumName):
			return mockResponse(200, checksum("0.73.0", current)), nil
		default:
			return nil, fmt.Errorf("unexpected route %s", r.URL.Path)
		}
	})
	for _, step := range []struct {
		normal, base string
		audits       int
	}{
		{sampleSum, sampleSum, 0}, {changed, sampleSum, 1}, {sampleSum, changed, 2}, {sampleSum, sampleSum, 2},
	} {
		current, baseSum = step.normal, step.base
		execSQL(t, db, `UPDATE frp_release_refresh SET retry_at=0`)
		if _, err := m.refresh(t.Context(), true); err != nil {
			t.Fatal(err)
		}
		if got := count(t, db, `SELECT COUNT(*) FROM frp_release_assets WHERE sha256=?`, sampleSum); got != 2 {
			t.Fatal(got)
		}
		if got := count(t, db, `SELECT COUNT(*) FROM audit_logs WHERE action='release.checksum_changed'`); got != step.audits {
			t.Fatal(got)
		}
		if a, err := m.Resolve(t.Context(), minimumFRP, "linux", "amd64"); err != nil || a.SHA256 != sampleSum {
			t.Fatal("baseline must remain usable with the built-in checksum", a, err)
		}
	}
	if _, err := m.Resolve(t.Context(), "0.73.0", "linux", "amd64"); err == nil || apierr.From(err).Code != "release_checksum_changed" {
		t.Fatal("quarantine must block new installs", err)
	}
	if a, err := m.ResolveForCurrent(t.Context(), "0.73.0", "linux", "amd64"); err != nil || a.SHA256 != sampleSum {
		t.Fatal("current configurations must use the pinned checksum", a, err)
	}
	if _, err := m.ResolveForCurrent(t.Context(), "0.73.0", "linux", "arm64"); err == nil || apierr.From(err).Code != "asset_unavailable" {
		t.Fatal("missing checksum must not fall back to upstream", err)
	}
	out := readCatalog(t, m)
	if reasonOf(out) != "checksum_changed" || out.CacheStatus != "stale" || out.Items[0].Support != "blocked" || out.Items[1].Support != "baseline" {
		t.Fatal(out)
	}
	refreshUnavailable = true
	execSQL(t, db, `UPDATE frp_release_refresh SET retry_at=0`)
	if _, err := m.refresh(t.Context(), true); err == nil {
		t.Fatal("expected a refresh error alongside quarantine")
	}
	both := readCatalog(t, m)
	if reasonOf(both) != "unavailable" || both.CacheStatus != "stale" || both.Items[0].Support != "blocked" ||
		both.LastSuccessAt == nil || out.LastSuccessAt == nil || !both.LastSuccessAt.Equal(*out.LastSuccessAt) {
		t.Fatal(both)
	}
	for _, v := range []string{"0.73.0", minimumFRP} {
		select {
		case e := <-sub.C:
			wantSupport := "blocked"
			if v == minimumFRP {
				wantSupport = "baseline"
			}
			if e.Topic != ReleaseChecksumChanged || e.EntityID != v || e.Data.(map[string]string)["support"] != wantSupport {
				t.Fatal(e)
			}
		default:
			t.Fatal("missing checksum-change event", v)
		}
	}
	if len(sub.C) != 0 {
		t.Fatal("duplicate quarantine event")
	}
}

func TestBadReleaseDoesNotBlockSeparateBaselineOrOtherVersions(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "partial.db"))
	m := New(Deps{DB: db, Baseline: fixtureBaseline})
	if a, err := m.Resolve(t.Context(), minimumFRP, "linux", "amd64"); err != nil || a.SHA256 != sampleSum {
		t.Fatal(a, err)
	}
	if got := readCatalog(t, m); got.CacheStatus != "empty" || len(got.Items) != 1 || got.Items[0].Support != "baseline" {
		t.Fatal(got)
	}
	var calls []string
	var malformedCached bool
	m.upstream.Transport = mockTransport(func(r *http.Request) (*http.Response, error) {
		u := r.URL.String()
		calls = append(calls, u)
		switch u {
		case releasePage:
			res := mockResponse(200, "["+mockRelease("0.74.0", "sha256:"+strings.Repeat("ff", 32))+","+mockRelease("0.73.0", "")+"]")
			res.Header.Set("ETag", `W/"partial"`)
			return res, nil
		case releaseAPI + "/tags/v" + minimumFRP:
			return mockResponse(200, mockRelease(minimumFRP, "")), nil
		case downloadURL(minimumFRP, checksumName):
			return mockResponse(200, checksum(minimumFRP, sampleSum)), nil
		case downloadURL("0.74.0", checksumName):
			return mockResponse(200, checksum("0.74.0", sampleSum)), nil // manifest disagrees with digest
		case downloadURL("0.73.0", checksumName):
			if malformedCached {
				return mockResponse(200, "invalid checksum manifest"), nil
			}
			return mockResponse(200, checksum("0.73.0", sampleSum)), nil
		default:
			return nil, errors.New("unexpected route")
		}
	})
	state, err := m.refresh(t.Context(), true)
	if err != nil || state.etag != "" || !state.hasCatalog {
		t.Fatal(state, err)
	}
	if len(calls) != 5 || calls[1] != releaseAPI+"/tags/v"+minimumFRP || calls[2] != downloadURL(minimumFRP, checksumName) {
		t.Fatal(calls)
	}
	out := readCatalog(t, m)
	if out.CacheStatus != "stale" || reasonOf(out) != "partial_refresh" || len(out.Items) != 3 || out.Items[0].Support != "blocked" {
		t.Fatal(out)
	}
	if _, err := m.Resolve(t.Context(), "0.74.0", "linux", "amd64"); err == nil {
		t.Fatal("malformed release installable")
	}
	if _, err := m.Resolve(t.Context(), "0.73.0", "linux", "amd64"); err != nil {
		t.Fatal(err)
	}
	malformedCached = true
	execSQL(t, db, `UPDATE frp_release_refresh SET retry_at=0`)
	if _, err := m.refresh(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if a, err := m.Resolve(t.Context(), "0.73.0", "linux", "amd64"); err != nil || a.SHA256 != sampleSum {
		t.Fatal("trusted release must survive bad metadata", a, err)
	}
	execSQL(t, db, `UPDATE frp_release_assets SET file_name='wrong-name.tar.gz' WHERE version='0.73.0'`)
	if _, err := m.Resolve(t.Context(), "0.73.0", "linux", "amd64"); err == nil {
		t.Fatal("cache filename mismatch accepted")
	}
}

func TestCanceledClientCannotBypassRefreshCooldown(t *testing.T) {
	m := New(Deps{DB: openDB(t, filepath.Join(t.TempDir(), "cancel.db"))})
	clock := m.now()
	m.now = func() time.Time { return clock }
	started, reply := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	m.upstream.Transport = mockTransport(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		close(started)
		<-reply
		if err := r.Context().Err(); err != nil {
			t.Error("browser canceled upstream request", err)
		}
		return mockResponse(503, ""), nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := m.refresh(ctx, true); done <- err }()
	select {
	case <-started:
	case err := <-done:
		t.Fatal(err)
	case <-time.After(2 * time.Second):
		t.Fatal("refresh did not reach upstream")
	}
	cancel()
	close(reply)
	if err := <-done; err == nil || apierr.From(err).Code != "upstream_unavailable" {
		t.Fatal(err)
	}
	s, err := m.refresh(t.Context(), true)
	if err == nil || s.retryAt < store.Millis(clock.Add(time.Minute)) || calls.Load() != 1 {
		t.Fatal(s, err, calls.Load())
	}
	if b := s.backoff(clock, "unavailable", 0); b.retryAt != store.Millis(clock.Add(2*time.Minute)) {
		t.Fatal(b)
	}
	if b := (refreshState{failures: 7}).backoff(clock, "unavailable", 0); b.retryAt != store.Millis(clock.Add(time.Hour)) {
		t.Fatal(b)
	}
}

func upgradeFixture(t *testing.T, num int) (*Module, *fakeGateway, *fakeEnqueuer, *time.Time, upgradeRequest) {
	t.Helper()
	db := openDB(t, filepath.Join(t.TempDir(), "work.db"))
	seedAsset(t, db, "0.73.0")
	req := upgradeRequest{Version: "0.73.0", AllowUntested: true}
	for n := 1; n <= num; n++ {
		iid := fmt.Sprintf("i%d", n)
		seedInstance(t, db, "n1", iid, "amd64", minimumFRP)
		req.InstanceIDs = append(req.InstanceIDs, iid)
	}
	g := &fakeGateway{handlers: map[protocol.Type]node.MessageHandler{}, offline: map[string]bool{}}
	now := time.Now()
	clock := func() time.Time { return now }
	f := &fakeEnqueuer{calls: map[string]int{}, fail: map[string]error{}, now: clock}
	m := New(Deps{DB: db, Gateway: g, Upgrades: f})
	m.now = clock
	return m, g, f, &now, req
}

func submitJob(t *testing.T, m *Module, req upgradeRequest) upgradeJob {
	t.Helper()
	j, err := m.submit(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return j
}
func advanceJobs(t *testing.T, m *Module) {
	t.Helper()
	if err := m.advance(t.Context()); err != nil {
		t.Fatal(err)
	}
}
func wantItems(t *testing.T, m *Module, j upgradeJob, status, code string) {
	t.Helper()
	j, err := readJob(t.Context(), m.DB, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range j.Items {
		if i.Status != status || i.ErrorCode != code {
			t.Fatal(i, j.Status)
		}
	}
}

func TestEndedJobNeverEnqueuesAfterRestore(t *testing.T) {
	for _, useHook := range []bool{true, false} {
		t.Run(fmt.Sprint("hook=", useHook), func(t *testing.T) {
			m, _, f, _, req := upgradeFixture(t, 2)
			j := submitJob(t, m, req)
			advanceJobs(t, m)
			if f.calls["i1"] != 1 || f.calls["i2"] != 0 {
				t.Fatal(f.calls)
			}
			if err := m.DB.Tx(t.Context(), func(tx *sql.Tx) error {
				execSQL(t, tx, `UPDATE node_commands SET status='expired',error_code='restored',finished_at=42 WHERE id=?`, j.ID+"-i1")
				if useHook {
					return ResetAfterRestore(t.Context(), tx)
				}
				execSQL(t, tx, `UPDATE upgrade_job_items SET status='failed',error_code='restored' WHERE job_id=?`, j.ID)
				execSQL(t, tx, `UPDATE upgrade_jobs SET status='failed',finished_at=42 WHERE id=?`, j.ID)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			advanceJobs(t, m)
			wantItems(t, m, j, "failed", "restored")
			current, err := readJob(t.Context(), m.DB, j.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := m.DB.Tx(t.Context(), func(tx *sql.Tx) error { return ResetAfterRestore(t.Context(), tx) }); err != nil {
				t.Fatal(err)
			}
			again, err := readJob(t.Context(), m.DB, j.ID)
			if err != nil || again.FinishedAt == nil || !again.FinishedAt.Equal(*current.FinishedAt) || len(f.calls) != 1 {
				t.Fatal(again, f.calls, err)
			}
			execSQL(t, m.DB, `DELETE FROM node_commands WHERE id=?`, j.ID+"-i1") // both cleanup paths release the command pin
			if retry := submitJob(t, m, req); retry.Status != "pending" {
				t.Fatal(retry)
			}
		})
	}
}

func TestRestoreSummarizesAfterClosingRemainingItems(t *testing.T) {
	for _, hook := range []bool{true, false} {
		t.Run(fmt.Sprint("hook=", hook), func(t *testing.T) {
			m, _, _, _, req := upgradeFixture(t, 2)
			j := submitJob(t, m, req)
			advanceJobs(t, m)
			execSQL(t, m.DB, `UPDATE node_commands SET status='succeeded',finished_at=42 WHERE id=?`, j.ID+"-i1")
			advanceJobs(t, m)
			if err := m.DB.Tx(t.Context(), func(tx *sql.Tx) error {
				execSQL(t, tx, `UPDATE node_commands SET status='expired',error_code='restored',finished_at=43 WHERE id=?`, j.ID+"-i2")
				if hook {
					return ResetAfterRestore(t.Context(), tx)
				}
				execSQL(t, tx, `UPDATE upgrade_job_items SET status='failed',error_code='restored' WHERE job_id=? AND status='pending'`, j.ID)
				execSQL(t, tx, `UPDATE upgrade_jobs SET status='failed',finished_at=43 WHERE id=?`, j.ID)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if !hook {
				advanceJobs(t, m)
			}
			got, err := readJob(t.Context(), m.DB, j.ID)
			if err != nil || got.Status != "partial" || got.FinishedAt == nil || got.Items[0].Status != "succeeded" ||
				got.Items[1].Status != "failed" || got.Items[1].ErrorCode != "restored" {
				t.Fatal(got, err)
			}
			if count(t, m.DB, `SELECT COUNT(*) FROM upgrade_item_runs WHERE job_id=? AND open_command_id IS NOT NULL`, j.ID) != 0 {
				t.Fatal("restore must release open command references")
			}
		})
	}
}

func TestUnqueuedItemsStopWhenNodeOfflineRevokedOrExpired(t *testing.T) {
	t.Run("offline", func(t *testing.T) {
		m, g, f, now, req := upgradeFixture(t, 2)
		j := submitJob(t, m, req)
		g.offline["n1"] = true
		advanceJobs(t, m)
		wantItems(t, m, j, "pending", "")
		*now = now.Add(offlineGrace - time.Second)
		advanceJobs(t, m)
		wantItems(t, m, j, "pending", "")
		*now = now.Add(time.Second)
		advanceJobs(t, m)
		wantItems(t, m, j, "failed", "node_offline")
		g.offline["n1"] = false
		advanceJobs(t, m)
		if len(f.calls) != 0 {
			t.Fatal(f.calls)
		}
	})
	t.Run("reconnection starts a new offline clock", func(t *testing.T) {
		m, g, _, now, req := upgradeFixture(t, 1)
		j := submitJob(t, m, req)
		g.offline["n1"] = true
		advanceJobs(t, m)
		*now = now.Add(offlineGrace - time.Second)
		// An online session was observed, even though it ended before the next advance tick.
		if err := m.onUpgradeConnect(t.Context(), "n1", protocol.Hello{}); err != nil {
			t.Fatal(err)
		}
		*now = now.Add(2 * time.Second)
		advanceJobs(t, m)
		wantItems(t, m, j, "pending", "")
		*now = now.Add(offlineGrace)
		advanceJobs(t, m)
		wantItems(t, m, j, "failed", "node_offline")
	})
	t.Run("revoked during offline backoff", func(t *testing.T) {
		m, g, f, _, req := upgradeFixture(t, 2)
		j := submitJob(t, m, req)
		g.offline["n1"] = true
		advanceJobs(t, m)
		execSQL(t, m.DB, `UPDATE node_credentials SET status='revoked'`)
		advanceJobs(t, m)
		wantItems(t, m, j, "failed", "node_credential_unavailable")
		if len(f.calls) != 0 {
			t.Fatal(f.calls)
		}
	})
	t.Run("expired", func(t *testing.T) {
		m, _, f, _, req := upgradeFixture(t, 3)
		j := submitJob(t, m, req)
		advanceJobs(t, m)
		if got := count(t, m.DB, `SELECT COUNT(*) FROM node_commands WHERE expires_at-created_at=?`, commandTTL.Milliseconds()); got != 1 {
			t.Fatal(got)
		}
		execSQL(t, m.DB, `UPDATE node_commands SET status='expired',error_code='expired',finished_at=42 WHERE id=?`, j.ID+"-i1")
		advanceJobs(t, m)
		advanceJobs(t, m)
		wantItems(t, m, j, "failed", "expired")
		if f.calls["i1"] != 1 || len(f.calls) != 1 {
			t.Fatal(f.calls)
		}
	})
}

func TestEnqueueRetriesAndNotImplemented(t *testing.T) {
	t.Run("persistent 500", func(t *testing.T) {
		m, _, f, now, req := upgradeFixture(t, 1)
		j := submitJob(t, m, req)
		f.fail["i1"] = errors.New("private renderer failure")
		for n := 1; n <= 5; n++ {
			advanceJobs(t, m)
			advanceJobs(t, m)
			if f.calls["i1"] != n {
				t.Fatal(f.calls)
			}
			if n < 5 {
				wantItems(t, m, j, "pending", "")
			}
			*now = now.Add(time.Minute)
		}
		advanceJobs(t, m)
		if f.calls["i1"] != 5 || count(t, m.DB, `SELECT COUNT(*) FROM node_commands`) != 0 {
			t.Fatal(f.calls)
		}
		wantItems(t, m, j, "failed", "upgrade_enqueue_failed")
	})
	t.Run("501", func(t *testing.T) {
		m, _, f, _, req := upgradeFixture(t, 1)
		f.readyErr = apierr.NotImplemented("test")
		if _, err := m.submit(t.Context(), req); err == nil || apierr.From(err).Status != 501 || count(t, m.DB, `SELECT COUNT(*) FROM upgrade_jobs`) != 0 {
			t.Fatal(err)
		}
		f.readyErr = nil
		j := submitJob(t, m, req)
		f.fail["i1"] = apierr.NotImplemented("test")
		advanceJobs(t, m)
		advanceJobs(t, m)
		if f.calls["i1"] != 1 || count(t, m.DB, `SELECT COUNT(*) FROM node_commands`) != 0 {
			t.Fatal(f.calls)
		}
		wantItems(t, m, j, "failed", "not_implemented")
	})
	for _, code := range []string{"waiting_dependency", "port_occupied"} {
		t.Run(code, func(t *testing.T) {
			m, _, f, now, req := upgradeFixture(t, 2)
			j := submitJob(t, m, req)
			f.fail["i1"] = apierr.Conflict(code, "wait")
			advanceJobs(t, m)
			advanceJobs(t, m)
			wantItems(t, m, j, "pending", "")
			if f.calls["i1"] != 1 || f.calls["i2"] != 1 {
				t.Fatal(f.calls)
			} // another instance may satisfy the dependency
			execSQL(t, m.DB, `UPDATE node_commands SET status='succeeded',finished_at=42 WHERE id=?`, j.ID+"-i2")
			*now = now.Add(dependencyGrace)
			advanceJobs(t, m)
			got, err := readJob(t.Context(), m.DB, j.ID)
			if err != nil || got.Items[0].ErrorCode != code || got.Items[0].Status != "failed" || got.Status != "partial" {
				t.Fatal(got, err)
			}
		})
	}
	for _, sendErr := range []error{context.DeadlineExceeded, context.Canceled} {
		t.Run(sendErr.Error(), func(t *testing.T) {
			m, _, f, now, req := upgradeFixture(t, 1)
			j := submitJob(t, m, req)
			f.fail["i1"] = sendErr
			for i := 0; i < 5; i++ {
				advanceJobs(t, m)
				*now = now.Add(time.Minute)
			}
			wantItems(t, m, j, "failed", "upgrade_enqueue_failed")
			if f.calls["i1"] != 5 || count(t, m.DB, `SELECT COUNT(*) FROM node_commands`) != 0 {
				t.Fatal("failed transaction was not rolled back or retries were not bounded", f.calls)
			}
		})
	}
	t.Run("outer cancellation does not count", func(t *testing.T) {
		m, _, f, _, req := upgradeFixture(t, 1)
		j := submitJob(t, m, req)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		m.Upgrades = cancelingEnqueuer{f, cancel}
		if err := m.advanceItem(ctx, workKey{j.ID, "i1"}); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if f.calls["i1"] != 1 || count(t, m.DB, `SELECT retry_count FROM upgrade_item_runs WHERE job_id=?`, j.ID) != 0 || count(t, m.DB, `SELECT COUNT(*) FROM node_commands`) != 0 {
			t.Fatal("cancellation must roll back the command and not consume a retry", f.calls)
		}
	})
	t.Run("online signal disagrees with enqueue", func(t *testing.T) {
		m, _, f, now, req := upgradeFixture(t, 1)
		j := submitJob(t, m, req)
		f.fail["i1"] = apierr.Conflict("node_offline", "offline at enqueue")
		advanceJobs(t, m)
		*now = now.Add(offlineGrace)
		advanceJobs(t, m)
		wantItems(t, m, j, "failed", "node_offline")
	})
	t.Run("total deadline includes node queue", func(t *testing.T) {
		m, _, f, now, req := upgradeFixture(t, 2)
		j := submitJob(t, m, req)
		advanceJobs(t, m)
		*now = now.Add(queueTTL)
		// A future retry must not postpone enforcing the total deadline.
		execSQL(t, m.DB, `UPDATE upgrade_item_runs SET next_attempt_at=? WHERE instance_id='i2'`, store.Millis(now.Add(time.Minute)))
		advanceJobs(t, m)
		got, err := readJob(t.Context(), m.DB, j.ID)
		if err != nil || got.Items[1].Status != "failed" || got.Items[1].ErrorCode != "expired" || f.calls["i2"] != 0 {
			t.Fatal(got, err, f.calls)
		}
	})
}

type cancelingEnqueuer struct {
	*fakeEnqueuer
	cancel context.CancelFunc
}

func (f cancelingEnqueuer) Upgrade(ctx context.Context, q store.Querier, job, iid, v string) (string, error) {
	_, _ = f.fakeEnqueuer.Upgrade(ctx, q, job, iid, v)
	f.cancel()
	return "", ctx.Err()
}

func TestConcurrentCreateAuditRollbackPinnedSHAAndInstanceRemoval(t *testing.T) {
	t.Run("atomic audit plus concurrent create", func(t *testing.T) {
		m, _, _, _, req := upgradeFixture(t, 1)
		audit := &testAudit{fail: true}
		m.Audit = audit
		if _, err := m.submit(t.Context(), req); err == nil {
			t.Fatal("expected audit failure")
		}
		for _, table := range []string{"upgrade_jobs", "upgrade_job_items", "upgrade_item_runs", "audit_logs"} {
			if count(t, m.DB, `SELECT COUNT(*) FROM `+table) != 0 {
				t.Fatal("left rolled-back rows", table)
			}
		}
		audit.fail = false
		start := make(chan struct{})
		results := make(chan error, 2)
		for range 2 {
			go func() { <-start; _, err := m.submit(t.Context(), req); results <- err }()
		}
		close(start)
		var success, conflicts int
		for range 2 {
			err := <-results
			switch {
			case err == nil:
				success++
			case apierr.From(err).Code == "upgrade_in_progress":
				conflicts++
			default:
				t.Fatal(err)
			}
		}
		if success != 1 || conflicts != 1 || count(t, m.DB, `SELECT COUNT(*) FROM audit_logs WHERE action='upgrade.create'`) != 1 {
			t.Fatal(success, conflicts)
		}
	})
	for _, tc := range []struct{ name, query, code string }{
		{"pinned checksum", `UPDATE frp_release_assets SET sha256='` + strings.Repeat("ac", 32) + `'`, "upgrade_asset_changed"},
		{"removed", `DELETE FROM instances WHERE id='i1'`, "instance_removed"},
		{"deleting", `UPDATE instances SET deleting_at=42 WHERE id='i1'`, "instance_deleting"},
		{"capability withdrawn", `UPDATE nodes SET capabilities='[]'`, "upgrade_unsupported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, f, _, req := upgradeFixture(t, 1)
			j := submitJob(t, m, req)
			if count(t, m.DB, `SELECT COUNT(*) FROM upgrade_item_runs WHERE job_id=? AND sha256=?`, j.ID, sampleSum) != 1 {
				t.Fatal("checksum not pinned at create")
			}
			execSQL(t, m.DB, tc.query)
			advanceJobs(t, m)
			wantItems(t, m, j, "failed", tc.code)
			if len(f.calls) != 0 {
				t.Fatal(f.calls)
			}
		})
	}
}

func TestLatestOutcomeIncludesInstanceAndSurvivesHistoryPrune(t *testing.T) {
	m, _, f, now, req := upgradeFixture(t, 1)
	j := submitJob(t, m, req)
	advanceJobs(t, m)
	execSQL(t, m.DB, `UPDATE node_commands SET status='failed',error_code='interrupted',finished_at=?`, store.Millis(*now))
	advanceJobs(t, m)
	wantItems(t, m, j, "rolled_back", "interrupted")
	*now = now.Add(time.Minute)
	execSQL(t, m.DB, `UPDATE instances SET desired_version='0.73.0',actual_version='0.73.0'`)
	latest := submitJob(t, m, req)
	wantItems(t, m, latest, "succeeded", "")
	out, err := m.UpgradeOutcomes(t.Context())
	if err != nil || len(out) != 1 || out[0].ID != latest.ID || out[0].InstanceID != "i1" || out[0].Name != "i1" || out[0].Status != "succeeded" || !out[0].FinishedAt.Equal(now.Truncate(time.Millisecond)) {
		t.Fatal(out, err)
	}
	advanceJobs(t, m)
	if f.calls["i1"] != 1 {
		t.Fatal(f.calls)
	}
	if err := m.pruneUpgrades(t.Context(), now.Add(upgradeHistory+time.Hour)); err != nil {
		t.Fatal(err)
	}
	if count(t, m.DB, `SELECT COUNT(*) FROM upgrade_jobs WHERE id=?`, j.ID) != 0 || count(t, m.DB, `SELECT COUNT(*) FROM upgrade_jobs WHERE id=?`, latest.ID) != 1 {
		t.Fatal("history retention did not preserve latest outcome")
	}
}

func TestLatestOutcomeAfterClockRollback(t *testing.T) {
	m, _, _, now, req := upgradeFixture(t, 1)
	previous := submitJob(t, m, req)
	advanceJobs(t, m)
	execSQL(t, m.DB, `UPDATE node_commands SET status='failed',error_code='interrupted',finished_at=? WHERE id=?`, store.Millis(*now), previous.ID+"-i1")
	advanceJobs(t, m)
	previousTime := now.Truncate(time.Millisecond)
	*now = now.Add(-time.Hour)
	queued := submitJob(t, m, req)
	advanceJobs(t, m)
	execSQL(t, m.DB, `UPDATE node_commands SET status='succeeded',finished_at=? WHERE id=?`, store.Millis(*now), queued.ID+"-i1")
	advanceJobs(t, m)
	wantLatest := func(j upgradeJob, at time.Time) {
		t.Helper()
		out, err := m.UpgradeOutcomes(t.Context())
		if err != nil || len(out) != 1 || out[0].ID != j.ID || out[0].Status != "succeeded" || !out[0].FinishedAt.Equal(at) {
			t.Fatal(out, err)
		}
	}
	wantLatest(queued, previousTime.Add(time.Millisecond))
	execSQL(t, m.DB, `UPDATE instances SET desired_version='0.73.0',actual_version='0.73.0'`)
	immediate := submitJob(t, m, req)
	wantLatest(immediate, previousTime.Add(2*time.Millisecond))
}

func TestResolveUpgradePinsTransactionalAssetAndSupportsMirror(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "mirror.db"))
	const v = "0.73.0"
	m := New(Deps{DB: db, Settings: fakeSettings{prefix: "https://mirror.example/frp/"}})
	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		name := archiveName(v, "amd64")
		execSQL(t, tx, "INSERT INTO frp_releases(version,prerelease,support,notes_url,fetched_at) VALUES(?,0,'untested','',0)", v)
		execSQL(t, tx, "INSERT INTO frp_release_assets(version,os,arch,file_name,sha256) VALUES(?,'linux','amd64',?,?)", v, name, sampleSum)
		asset, err := m.ResolveUpgrade(t.Context(), tx, v, "linux", "amd64")
		if err != nil || asset.SHA256 != sampleSum || asset.URL != "https://mirror.example/frp/"+downloadURL(v, name) {
			t.Fatal(asset, err)
		}
		execSQL(t, tx, "INSERT INTO frp_release_issues(version,reason) VALUES(?,'checksum_changed')", v)
		if _, err := m.ResolveUpgrade(t.Context(), tx, v, "linux", "amd64"); err == nil || apierr.From(err).Code != "release_checksum_changed" {
			t.Fatal(err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The writer owns the immediate transaction while all other writers wait.
// The settings read must use that transaction even when the pool is full.
func TestResolveUpgradeRealSettingsWithSaturatedPool(t *testing.T) {
	for _, tc := range []struct{ limit, writers int }{{1, 0}, {8, 9}} {
		t.Run(fmt.Sprintf("pool=%d,writers=%d", tc.limit, tc.writers), func(t *testing.T) {
			db := openDB(t, filepath.Join(t.TempDir(), "mirror.db"))
			db.SetMaxOpenConns(tc.limit)
			const v = "0.73.0"
			seedAsset(t, db, v)
			m := New(Deps{DB: db, Settings: settings.New(settings.Deps{DB: db})})
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			results := make(chan error, tc.writers)
			started := false
			err := db.Tx(ctx, func(tx *sql.Tx) error {
				// Uncommitted mirror must be visible through the transaction snapshot.
				if _, err := tx.ExecContext(ctx, "INSERT INTO settings(key,value,updated_at) VALUES('general.frp_download_mirror',?,0)", `"https://mirror.example/frp"`); err != nil {
					return err
				}
				waits := db.Stats().WaitCount
				started = true
				for range tc.writers {
					go func() {
						results <- db.Tx(ctx, func(w *sql.Tx) error {
							_, err := w.ExecContext(ctx, "UPDATE frp_releases SET fetched_at=fetched_at+1 WHERE version=?", v)
							return err
						})
					}()
				}
				if tc.writers > 0 {
					tick := time.NewTicker(5 * time.Millisecond)
					defer tick.Stop()
					for db.Stats().InUse != tc.limit || db.Stats().WaitCount-waits < int64(tc.writers-tc.limit+1) {
						select {
						case <-ctx.Done():
							return ctx.Err()
						case <-tick.C:
						}
					}
				}
				a, err := m.ResolveUpgrade(ctx, tx, v, "linux", "amd64")
				if err != nil {
					return err
				}
				if a.SHA256 != sampleSum || a.URL != "https://mirror.example/frp/"+downloadURL(v, archiveName(v, "amd64")) {
					return fmt.Errorf("wrong asset: %+v", a)
				}
				return nil
			})
			if started {
				for range tc.writers {
					if e := <-results; e != nil && err == nil {
						err = e
					}
				}
			}
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
