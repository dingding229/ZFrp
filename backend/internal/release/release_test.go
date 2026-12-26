package release

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/settings"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

func openDB(t *testing.T, path string) *store.DB {
	t.Helper()
	db, err := store.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	return db
}

func execSQL(t *testing.T, db store.Querier, q string, params ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), q, params...); err != nil {
		t.Fatal(err)
	}
}

var sampleSum = strings.Repeat("ab", 32)

func seedAsset(t *testing.T, db *store.DB, v string) {
	t.Helper()
	execSQL(t, db, `INSERT INTO frp_releases(version,published_at,prerelease,support,notes_url,fetched_at)
		VALUES (?,1,?,?,?,1)`, v, strings.Contains(v, "-"), support(v, strings.Contains(v, "-")), githubReleases+"/tag/v"+v)
	execSQL(t, db, `INSERT INTO frp_release_assets(version,os,arch,file_name,sha256) VALUES(?,'linux','amd64',?,?)`, v, archiveName(v, "amd64"), sampleSum)
}

func seedInstance(t *testing.T, db *store.DB, nid, iid, platform, actual string) {
	t.Helper()
	execSQL(t, db, `INSERT INTO nodes(id,name,role,os,arch,capabilities,created_at,updated_at) VALUES(?,?,'frps','linux',?,'["upgrade"]',0,0) ON CONFLICT(id) DO NOTHING`, nid, nid, platform)
	execSQL(t, db, `INSERT INTO node_credentials(id,node_id,secret_hash,status,created_at) VALUES(?,?,?,'active',0) ON CONFLICT(id) DO NOTHING`, nid+"-cred", nid, []byte(nid))
	execSQL(t, db, `INSERT INTO instances(id,node_id,kind,name,desired_version,actual_version,created_at,updated_at) VALUES(?,?,'frps',?,?,?,0,0)`, iid, nid, iid, minimumFRP, actual)
}

type mockTransport func(*http.Request) (*http.Response, error)

func (f mockTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type fakeSettings struct{ prefix string }

func (f fakeSettings) GetFrom(context.Context, store.Querier) (settings.Settings, error) {
	return settings.Settings{FRPDownloadMirror: f.prefix}, nil
}

func TestCatalogRefreshHTTPAndRestart(t *testing.T) {
	const originalDate = "Tue, 01 Dec 2026 00:00:00 GMT"
	path := filepath.Join(t.TempDir(), "release.db")
	db := openDB(t, path)
	seedInstance(t, db, "n1", "i1", "amd64", "0.45.0")
	var mode atomic.Value
	mode.Store("refresh")
	var checksums, listings atomic.Int64
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("unexpected authorization")
		}
		if r.URL.Path == "/repos/fatedier/frp/releases" {
			listings.Add(1)
			if r.URL.Query().Get("per_page") != "20" {
				t.Error("expected bounded page")
			}
			switch mode.Load() {
			case "cached":
				if r.Header.Get("If-None-Match") != `"catalog-1"` || r.Header.Get("If-Modified-Since") != originalDate {
					t.Error("validators not persisted")
				}
				w.WriteHeader(http.StatusNotModified)
				return
			case "rate_limited":
				w.Header().Set("X-RateLimit-Remaining", "0")
				w.Header().Set("Retry-After", "180")
				w.WriteHeader(http.StatusForbidden)
				return
			case "unavailable":
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			case "malformed":
				io.WriteString(w, `{"unexpected":true}`)
				return
			}
			w.Header().Set("ETag", `"catalog-1"`)
			w.Header().Set("Last-Modified", originalDate)
			fmt.Fprint(w, `[
			{"tag_name":"v0.72.1","published_at":"2026-12-01T00:00:00Z","assets":[{"name":"frp_sha256_checksums.txt"},{"name":"frp_0.72.1_linux_amd64.tar.gz"}]},
			{"tag_name":"v0.100.0-rc.2","prerelease":true,"published_at":"2026-12-03T00:00:00Z","assets":[{"name":"frp_sha256_checksums.txt"},{"name":"frp_0.100.0-rc.2_linux_amd64.tar.gz"}]},
			{"tag_name":"v0.73.0","published_at":"2026-12-02T00:00:00Z","assets":[{"name":"frp_sha256_checksums.txt"},{"name":"frp_0.73.0_linux_amd64.tar.gz"}]},
			{"tag_name":"v0.70.0","published_at":"2026-12-01T00:00:00Z"},
			{"tag_name":"v0.99.0","draft":true} ]`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/frp_sha256_checksums.txt") {
			checksums.Add(1)
			v := strings.Split(r.URL.Path, "/")[5][1:]
			if mode.Load() == "bad_sum" && v == "0.73.0" {
				io.WriteString(w, "not a checksum")
				return
			}
			fmt.Fprintf(w, "%s  %s\n", sampleSum, archiveName(v, "amd64"))
			return
		}
		t.Error("unexpected upstream path", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mock.Close()
	mockURL, _ := url.Parse(mock.URL)
	transport := mockTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host {
		case "api.github.com", "github.com":
		default:
			return nil, errors.New("unexpected outbound host")
		}
		copy := r.Clone(r.Context())
		copy.URL.Scheme, copy.URL.Host = mockURL.Scheme, mockURL.Host
		return mock.Client().Transport.RoundTrip(copy)
	})
	newModule := func(db *store.DB) *Module {
		m := New(Deps{DB: db, Baseline: fixtureBaseline})
		m.upstream.Transport = transport
		return m
	}
	m := newModule(db)
	list := func(wantStatus, reason string) []releaseEntry {
		t.Helper()
		out := readCatalog(t, m)
		if out.CacheStatus != wantStatus || reasonOf(out) != reason {
			t.Fatalf("status=%+v want %q %q", out, wantStatus, reason)
		}
		return out.Items
	}
	if got := list("empty", ""); len(got) != 2 || got[0].Support != "baseline" || got[1].Version != "0.45.0" || got[1].Support != "blocked" {
		t.Fatal(got)
	}
	w := httptest.NewRecorder()
	if err := m.refreshReleases(w, httptest.NewRequest("POST", "/frp-releases/refresh", nil)); err != nil {
		t.Fatal(err)
	}
	if w.Code != 200 || readCatalog(t, m).LastSuccessAt == nil || w.Header().Get("X-Frp-Release-Last-Success") != "" {
		t.Fatal(w.Result())
	}
	items := list("fresh", "")
	if len(items) != 5 || items[0].Version != "0.73.0" || items[0].Support != "untested" || items[1].Support != "baseline" || !items[4].Prerelease || items[2].Support != "blocked" {
		t.Fatal(items)
	}
	if listings.Load() != 1 || checksums.Load() != 3 {
		t.Fatalf("requests lists=%d checksums=%d", listings.Load(), checksums.Load())
	}
	a, err := m.Resolve(t.Context(), "0.72.1", "linux", "amd64")
	if err != nil || a.SHA256 != sampleSum || a.URL != downloadURL("0.72.1", a.FileName) {
		t.Fatal(a, err)
	}
	m.Settings = fakeSettings{"https://mirror.example/"}
	mirrored, err := m.Resolve(t.Context(), "0.72.1", "linux", "amd64")
	if err != nil || mirrored.SHA256 != a.SHA256 || mirrored.URL != "https://mirror.example/"+a.URL {
		t.Fatal(mirrored, err)
	}
	if _, err := m.Resolve(t.Context(), "0.72.1", "linux", "arm64"); apierr.From(err).Code != "asset_unavailable" {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openDB(t, path)
	m = newModule(db)
	for _, tc := range []struct {
		mode, status string
		wantError    bool
	}{
		{"cached", "", false}, {"rate_limited", "rate_limited", true}, {"unavailable", "unavailable", true}, {"malformed", "invalid_response", true}, {"bad_sum", "partial_refresh", false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			mode.Store(tc.mode)
			execSQL(t, db, `UPDATE frp_release_refresh SET retry_at=0`)
			w := httptest.NewRecorder()
			err := m.refreshReleases(w, httptest.NewRequest("POST", "/frp-releases/refresh", nil))
			if (err != nil) != tc.wantError || (err != nil && apierr.From(err).Status != http.StatusBadGateway) {
				t.Fatal(err)
			}
			cacheStatus := "fresh"
			if tc.status != "" {
				cacheStatus = "stale"
			}
			if got := list(cacheStatus, tc.status); len(got) != len(items) {
				t.Fatal(got)
			}
			if tc.mode == "cached" && checksums.Load() != 3 {
				t.Fatal("304 fetched checksums")
			}
			if readCatalog(t, m).LastSuccessAt == nil {
				t.Fatal("successful cache timestamp lost")
			}
			if tc.mode == "rate_limited" {
				before := listings.Load()
				if _, err := m.refresh(t.Context(), true); err == nil || listings.Load() != before || w.Header().Get("Retry-After") == "" {
					t.Fatal("rate limit not honored")
				}
			}
		})
	}
	m.upstream.Transport = mockTransport(func(*http.Request) (*http.Response, error) { return nil, errors.New("private transport detail") })
	execSQL(t, db, `UPDATE frp_release_refresh SET retry_at=0`)
	state, err := m.refresh(t.Context(), true)
	if err == nil || strings.Contains(err.Error(), "private transport detail") || state.status != "unavailable" {
		t.Fatal(state, err)
	}
}

func TestUpstreamRedirectAndBounds(t *testing.T) {
	m := New(Deps{})
	endpoint := downloadURL(minimumFRP, checksumName)
	for _, tc := range []struct {
		url     string
		allowed bool
	}{
		{"https://release-assets.githubusercontent.com/github-production-release-asset/123?download=1", true},
		{"https://objects.githubusercontent.com/github-production-release-asset-2e65be/123", true},
		{"https://github.com/other/project/releases/download/v1/x", false},
		{"https://release-assets.githubusercontent.com:8443/github-production-release-asset/123", false},
		{"https://release-assets.githubusercontent.com.example/github-production-release-asset/123", false},
		{"https://api.github.com/repos/fatedier/frp/releases", false},
		{"http://release-assets.githubusercontent.com/github-production-release-asset/123", false},
		{"https://example.com/github-production-release-asset/123", false},
	} {
		t.Run(tc.url, func(t *testing.T) {
			calls := 0
			m.upstream.Transport = mockTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return &http.Response{StatusCode: 302, Header: http.Header{"Location": {tc.url}}, Body: http.NoBody}, nil
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok")), Header: http.Header{}}, nil
			})
			_, _, _, err := m.getOfficial(t.Context(), endpoint, 64, refreshState{})
			if tc.allowed && (err != nil || calls != 2) || !tc.allowed && (err == nil || calls != 1) {
				t.Fatal(calls, err)
			}
		})
	}
	m.upstream.Transport = mockTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(strings.Repeat("x", 65))), ContentLength: -1, Header: http.Header{}}, nil
	})
	if _, _, _, err := m.getOfficial(t.Context(), endpoint, 64, refreshState{}); err == nil {
		t.Fatal("accepted oversize body")
	}
	for _, body := range []string{"", sampleSum + "  other.tar.gz", sampleSum + "  asset.tar.gz\n" + sampleSum + "  asset.tar.gz"} {
		if _, err := parseChecksums([]byte(body), map[string]string{"asset.tar.gz": "amd64"}); err == nil {
			t.Fatalf("accepted %q", body)
		}
	}
}

type fakeGateway struct {
	handlers map[protocol.Type]node.MessageHandler
	offline  map[string]bool
}

func (g *fakeGateway) Online(n string) bool { return !g.offline[n] }
func (g *fakeGateway) Enqueue(context.Context, store.Querier, string, protocol.Type, any) (string, error) {
	return "", errors.New("unexpected direct enqueue")
}
func (g *fakeGateway) Call(context.Context, string, protocol.Type, any) (protocol.Envelope, error) {
	return protocol.Envelope{}, errors.New("unexpected transient send")
}
func (g *fakeGateway) Handle(typ protocol.Type, h node.MessageHandler) { g.handlers[typ] = h }
func (g *fakeGateway) OnConnect(node.ConnectHandler)                   {}

type fakeEnqueuer struct {
	calls    map[string]int
	readyErr error
	fail     map[string]error
	now      func() time.Time
}

func (f *fakeEnqueuer) CheckUpgrade(context.Context) error { return f.readyErr }

func (f *fakeEnqueuer) Upgrade(ctx context.Context, q store.Querier, job, iid, v string) (string, error) {
	f.calls[iid]++
	var nid string
	if err := q.QueryRowContext(ctx, `SELECT node_id FROM instances WHERE id=?`, iid).Scan(&nid); err != nil {
		return "", err
	}
	cid := job + "-" + iid
	now := time.Now()
	if f.now != nil {
		now = f.now()
	}
	_, err := q.ExecContext(ctx, `INSERT INTO node_commands(id,node_id,type,payload_enc,status,created_at,expires_at) VALUES(?,?,?,?,'pending',?,?)`,
		cid, nid, protocol.TypeInstanceUpgrade, []byte(v), store.Millis(now), store.Millis(now.Add(time.Hour)))
	if f.fail[iid] != nil && err == nil {
		return "", f.fail[iid]
	}
	if err == nil && iid == "i-reject" {
		return "", apierr.Conflict("agent_unsupported", "not safe to expose detail")
	}
	return cid, err
}

func TestUpgradeBatchPersistsAndDoesNotReenqueue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upgrade.db")
	db := openDB(t, path)
	seedAsset(t, db, "0.73.0")
	for _, seed := range [][3]string{{"n1", "i-1", "amd64"}, {"n1", "i-2", "amd64"}, {"n2", "i-3", "amd64"}, {"n3", "i-reject", "amd64"}, {"n4", "i-unsupported", "arm64"}} {
		seedInstance(t, db, seed[0], seed[1], seed[2], minimumFRP)
	}
	ctx := t.Context()
	bus := events.NewBus()
	sub := bus.Subscribe(32)
	defer sub.Close()
	g := &fakeGateway{handlers: map[protocol.Type]node.MessageHandler{}, offline: map[string]bool{}}
	f := &fakeEnqueuer{calls: map[string]int{}}
	newModule := func(db *store.DB) *Module { return New(Deps{DB: db, Gateway: g, Upgrades: f, Bus: bus}) }
	m := newModule(db)
	req := upgradeRequest{Version: "0.73.0", InstanceIDs: []string{"i-1", "i-2", "i-3", "i-reject", "i-unsupported"}}
	if _, err := m.submit(ctx, req); err == nil || apierr.From(err).Code != "untested_version" {
		t.Fatal(err)
	}
	req.AllowUntested = true
	g.offline["n2"] = true
	if _, err := m.submit(ctx, req); err == nil || apierr.From(err).Code != "node_offline" {
		t.Fatal(err)
	}
	g.offline["n2"] = false
	job, err := m.submit(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(job.Items) != 5 || job.FinishedAt != nil {
		t.Fatal(job)
	}
	if _, err := m.submit(ctx, req); err == nil || apierr.From(err).Code != "upgrade_in_progress" {
		t.Fatal(err)
	}
	if err := m.advance(ctx); err != nil {
		t.Fatal(err)
	}
	if f.calls["i-1"] != 1 || f.calls["i-2"] != 0 || f.calls["i-3"] != 1 || f.calls["i-reject"] != 1 || f.calls["i-unsupported"] != 0 {
		t.Fatal(f.calls)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM node_commands`).Scan(&count); err != nil || count != 2 {
		t.Fatal(count, err)
	}
	progress := func(nid, iid, stage string) {
		t.Helper()
		e, err := protocol.NewEnvelope("msg", protocol.TypeProgress, job.ID+"-"+iid, protocol.Progress{Stage: stage})
		if err != nil {
			t.Fatal(err)
		}
		if err := g.handlers[protocol.TypeProgress](ctx, nid, e); err != nil {
			t.Fatal(err)
		}
	}
	progress("n2", "i-1", "checking") // wrong node
	progress("n1", "i-1", "switching")
	progress("n1", "i-1", "downloading") // no regression
	job, err = readJob(ctx, db, job.ID)
	if err != nil || job.Items[0].Status != "switching" {
		t.Fatal(job, err)
	}
	result := func(iid, status, code string) {
		t.Helper()
		execSQL(t, db, `UPDATE node_commands SET status=?,error_code=?,error_message='private detail',finished_at=? WHERE id=?`, status, code, store.Millis(time.Now()), job.ID+"-"+iid)
	}
	result("i-3", "failed", "rolled_back") // gateway commits this just before restart
	if _, err := db.ExecContext(ctx, `DELETE FROM node_commands WHERE id=?`, job.ID+"-i-3"); err == nil {
		t.Fatal("unreconciled command was pruned")
	}
	execSQL(t, db, `DELETE FROM instances WHERE id='i-3'`) // the job must preserve the instance/result
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openDB(t, path)
	m = newModule(db)
	if err := m.advance(ctx); err != nil {
		t.Fatal(err)
	}
	if f.calls["i-1"] != 1 || f.calls["i-3"] != 1 || f.calls["i-2"] != 0 {
		t.Fatal(f.calls)
	}
	execSQL(t, db, `DELETE FROM node_commands WHERE id=?`, job.ID+"-i-3") // terminal status is now independently durable
	result("i-1", "succeeded", "")
	if err := m.advance(ctx); err != nil {
		t.Fatal(err)
	}
	if f.calls["i-2"] != 1 {
		t.Fatal(f.calls)
	}
	result("i-2", "expired", "expired")
	if err := m.advance(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.advance(ctx); err != nil {
		t.Fatal(err)
	}
	job, err = readJob(ctx, db, job.ID)
	if err != nil || job.Status != "partial" || job.FinishedAt == nil {
		t.Fatal(job, err)
	}
	want := map[string]string{"i-1": "succeeded", "i-2": "failed", "i-3": "rolled_back", "i-reject": "failed", "i-unsupported": "failed"}
	for _, item := range job.Items {
		if item.Status != want[item.InstanceID] || strings.Contains(item.ErrorMessage, "private detail") {
			t.Fatal(item)
		}
	}
	outcomes, err := m.UpgradeOutcomes(ctx)
	if err != nil || len(outcomes) != len(want) {
		t.Fatal(outcomes, err)
	}
	for _, o := range outcomes {
		if o.ID != job.ID || o.FinishedAt.IsZero() || o.Status != want[o.InstanceID] || o.Name == "" {
			t.Fatal(o)
		}
	}
	terminals := map[string]int{}
	for len(sub.C) > 0 {
		e := <-sub.C
		data, ok := e.Data.(upgradeEvent)
		if !ok || e.Topic != events.UpgradeChanged || e.EntityID != job.ID || data.JobID != job.ID {
			t.Fatal(e)
		}
		if stageRank[data.Status] == 0 {
			if data.Status != want[data.InstanceID] {
				t.Fatal(data)
			}
			terminals[data.InstanceID]++
		}
	}
	for iid := range want {
		if terminals[iid] != 1 {
			t.Fatal(terminals)
		}
	}
	w := httptest.NewRecorder()
	if err := m.listUpgrades(w, httptest.NewRequest("GET", "/upgrades?page_size=1", nil)); err != nil || !strings.Contains(w.Body.String(), `"total":1`) {
		t.Fatal(w.Body.String(), err)
	}
	r := httptest.NewRequest("GET", "/upgrades/"+job.ID, nil)
	r.SetPathValue("id", job.ID)
	w = httptest.NewRecorder()
	if err := m.getUpgrade(w, r); err != nil || !strings.Contains(w.Body.String(), `"status":"partial"`) {
		t.Fatal(w.Body.String(), err)
	}
}
