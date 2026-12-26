package release

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/store"
	"github.com/dingding229/ZFrp/backend/internal/version"
)

const (
	releaseAPI      = "https://api.github.com/repos/fatedier/frp/releases"
	releasePage     = releaseAPI + "?per_page=20"
	checksumName    = "frp_sha256_checksums.txt"
	maxReleaseBody  = 8 << 20
	maxChecksumBody = 64 << 10
	refreshInterval = 6 * time.Hour
)

const ReleaseChecksumChanged events.Topic = "release.checksum_changed"

type refreshState struct {
	etag, modified, status string
	succeeded              sql.NullInt64
	retryAt                int64
	failures               int
	hasCatalog             bool
}

func (m *Module) refreshState(ctx context.Context) (refreshState, error) {
	s := refreshState{status: "empty"}
	err := m.DB.QueryRowContext(ctx, `SELECT etag,last_modified,status,succeeded_at,retry_at,failures,has_catalog FROM frp_release_refresh WHERE id=1`).
		Scan(&s.etag, &s.modified, &s.status, &s.succeeded, &s.retryAt, &s.failures, &s.hasCatalog)
	if errors.Is(err, sql.ErrNoRows) {
		return s, nil
	}
	return s, err
}

func (s refreshState) save(ctx context.Context, q store.Querier) error {
	_, err := q.ExecContext(ctx, `INSERT INTO frp_release_refresh(id,etag,last_modified,status,succeeded_at,retry_at,failures,has_catalog) VALUES(1,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET etag=excluded.etag,last_modified=excluded.last_modified,status=excluded.status,
		succeeded_at=excluded.succeeded_at,retry_at=excluded.retry_at,failures=excluded.failures,has_catalog=excluded.has_catalog`,
		s.etag, s.modified, s.status, s.succeeded, s.retryAt, s.failures, s.hasCatalog)
	return err
}

func (s refreshState) errorReason() string {
	switch s.status {
	case "empty", "fresh":
		return ""
	default:
		return s.status
	}
}

func (s refreshState) backoff(now time.Time, reason string, retryAt int64) refreshState {
	s.status = reason
	s.failures = min(s.failures+1, 7)
	s.retryAt = max(retryAt, store.Millis(now.Add(min(time.Minute<<uint(s.failures-1), time.Hour))))
	return s
}

func (s refreshState) upstreamError() error {
	message := "无法访问 frp 官方发布服务，已保留现有缓存"
	switch s.status {
	case "rate_limited":
		message = "frp 官方发布服务限制了请求频率，已保留现有缓存"
	case "invalid_response":
		message = "frp 官方发布数据异常，已保留现有缓存"
	}
	return apierr.New(http.StatusBadGateway, "upstream_unavailable", message)
}

func upstreamClient() *http.Client {
	return &http.Client{
		Timeout: 12 * time.Second,
		Transport: &http.Transport{
			Proxy:                  http.ProxyFromEnvironment,
			DialContext:            (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			ForceAttemptHTTP2:      true,
			TLSHandshakeTimeout:    5 * time.Second,
			ResponseHeaderTimeout:  8 * time.Second,
			IdleConnTimeout:        45 * time.Second,
			MaxResponseHeaderBytes: 64 << 10,
		},
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) >= 4 || !allowRedirect(via[0].URL, r.URL) {
				return errors.New("unauthorized official release redirect")
			}
			return nil
		},
	}
}

func allowRedirect(initial, next *url.URL) bool {
	if next.Scheme != "https" || next.User != nil || next.Port() != "" || next.Fragment != "" {
		return false
	}
	if initial.Host == "api.github.com" {
		return initial.String() == next.String()
	}
	if initial.Host != "github.com" {
		return false
	}
	switch next.Host {
	case "github.com":
		return initial.String() == next.String()
	case "release-assets.githubusercontent.com", "objects.githubusercontent.com":
		p := next.EscapedPath()
		return strings.HasPrefix(p, "/github-production-release-asset/") || strings.HasPrefix(p, "/github-production-release-asset-2e65be/")
	default:
		return false
	}
}

type upstreamFailure struct {
	status  string
	retryAt int64
}

func (e *upstreamFailure) Error() string { return e.status }
func invalidUpstream() error             { return &upstreamFailure{status: "invalid_response"} }

func limitRetry(h http.Header, now time.Time) int64 {
	t := now.Add(time.Hour)
	var times []time.Time
	if n, err := strconv.ParseInt(h.Get("Retry-After"), 10, 32); err == nil && n >= 0 {
		times = append(times, now.Add(time.Duration(n)*time.Second))
	} else if date, err := http.ParseTime(h.Get("Retry-After")); err == nil {
		times = append(times, date)
	}
	if h.Get("X-RateLimit-Remaining") == "0" {
		if n, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			times = append(times, time.Unix(n, 0))
		}
	}
	if len(times) > 0 {
		t = now.Add(time.Minute)
		for _, date := range times {
			if date.After(t) {
				t = date
			}
		}
	}
	if ceiling := now.Add(24 * time.Hour); ceiling.Before(t) {
		t = ceiling
	}
	return store.Millis(t)
}

func (m *Module) getOfficial(ctx context.Context, endpoint string, maxBytes int64, s refreshState) ([]byte, http.Header, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, nil, 0, invalidUpstream()
	}
	if endpoint == releasePage {
		if s.etag != "" {
			req.Header.Set("If-None-Match", s.etag)
		}
		if s.modified != "" {
			req.Header.Set("If-Modified-Since", s.modified)
		}
	}
	if req.URL.Host == "api.github.com" {
		req.Header.Set("Accept", "application/vnd.github+json")
	}
	res, err := m.upstream.Do(req)
	if err != nil {
		return nil, nil, 0, &upstreamFailure{status: "unavailable"}
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusNotModified:
		if endpoint == releasePage && s.succeeded.Valid && (s.etag != "" || s.modified != "") {
			return nil, res.Header, res.StatusCode, nil
		}
		return nil, nil, 0, invalidUpstream()
	case http.StatusTooManyRequests:
		return nil, nil, 0, &upstreamFailure{status: "rate_limited", retryAt: limitRetry(res.Header, m.now())}
	case http.StatusForbidden:
		if res.Header.Get("X-RateLimit-Remaining") == "0" || res.Header.Get("Retry-After") != "" {
			return nil, nil, 0, &upstreamFailure{status: "rate_limited", retryAt: limitRetry(res.Header, m.now())}
		}
		// GitHub 也会以 403 报告次级限制，未必附带 Retry-After。
		return nil, nil, 0, &upstreamFailure{status: "unavailable", retryAt: limitRetry(res.Header, m.now())}
	case http.StatusOK:
	default:
		return nil, nil, 0, &upstreamFailure{status: "unavailable"}
	}
	if res.ContentLength > maxBytes {
		return nil, nil, 0, invalidUpstream()
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, maxBytes+1))
	if err != nil {
		return nil, nil, 0, &upstreamFailure{status: "unavailable"}
	}
	if int64(len(b)) > maxBytes {
		return nil, nil, 0, invalidUpstream()
	}
	return b, res.Header, res.StatusCode, nil
}

type githubRelease struct {
	Tag         string    `json:"tag_name"`
	Draft       bool      `json:"draft"`
	Prerelease  bool      `json:"prerelease"`
	PublishedAt time.Time `json:"published_at"`
	Assets      []struct {
		Name   string `json:"name"`
		Digest string `json:"digest"`
	} `json:"assets"`
}

type fetchedRelease struct {
	entry   releaseEntry
	assets  map[string]string // arch -> SHA256 from the official manifest
	digests map[string]string // arch -> SHA256 from GitHub metadata, if supplied
	failure *upstreamFailure
}

func releaseMetadata(r githubRelease) releaseEntry {
	v := strings.TrimPrefix(r.Tag, "v")
	pre := r.Prerelease || strings.Contains(v, "-")
	e := releaseEntry{Version: v, Support: support(v, pre), Prerelease: pre, NotesURL: githubReleases + "/tag/" + r.Tag}
	if !r.PublishedAt.IsZero() {
		e.PublishedAt = &r.PublishedAt
	}
	return e
}

func (m *Module) fetchCatalog(ctx context.Context, s refreshState) ([]fetchedRelease, http.Header, int, error) {
	raw, headers, code, err := m.getOfficial(ctx, releasePage, maxReleaseBody, s)
	if err != nil || code == http.StatusNotModified {
		return nil, headers, code, err
	}
	var page []githubRelease
	if json.Unmarshal(raw, &page) != nil || len(page) == 0 || len(page) > 20 {
		return nil, nil, 0, invalidUpstream()
	}
	seen := map[string]bool{}
	valid := []githubRelease{}
	var baseline *githubRelease
	for _, r := range page {
		if r.Draft || !strings.HasPrefix(r.Tag, "v") || !validVersion(r.Tag[1:]) {
			continue
		}
		if seen[r.Tag] {
			return nil, nil, 0, invalidUpstream()
		}
		seen[r.Tag] = true
		if r.Tag == "v"+version.BaselineFRP {
			r := r
			baseline = &r
		} else {
			valid = append(valid, r)
		}
	}
	if len(seen) == 0 {
		return nil, nil, 0, invalidUpstream()
	}
	items := []fetchedRelease{}
	if baseline == nil {
		raw, _, _, err := m.getOfficial(ctx, releaseAPI+"/tags/v"+version.BaselineFRP, maxReleaseBody, refreshState{})
		var b githubRelease
		if err == nil && (json.Unmarshal(raw, &b) != nil || b.Tag != "v"+version.BaselineFRP || b.Draft || b.Prerelease) {
			err = invalidUpstream()
		}
		if err != nil {
			items = append(items, fetchedRelease{entry: releaseMetadata(githubRelease{Tag: "v" + version.BaselineFRP}), failure: failureOf(err)})
		} else {
			baseline = &b
		}
	}
	if baseline != nil {
		items = append(items, m.fetchRelease(ctx, *baseline))
	}
	var rate *upstreamFailure
	if len(items) > 0 && items[0].failure != nil && items[0].failure.status == "rate_limited" {
		rate = items[0].failure
	}
	for _, r := range valid {
		var f fetchedRelease
		if rate != nil || ctx.Err() != nil {
			f = fetchedRelease{entry: releaseMetadata(r), failure: rate}
			if f.failure == nil {
				f.failure = &upstreamFailure{status: "unavailable"}
			}
		} else {
			f = m.fetchRelease(ctx, r)
		}
		if f.failure != nil && f.failure.status == "rate_limited" {
			rate = f.failure
		}
		items = append(items, f)
	}
	return items, headers, code, nil
}

func failureOf(err error) *upstreamFailure {
	var f *upstreamFailure
	if errors.As(err, &f) {
		return f
	}
	return &upstreamFailure{status: "unavailable"}
}

func (m *Module) fetchRelease(ctx context.Context, r githubRelease) fetchedRelease {
	f := fetchedRelease{entry: releaseMetadata(r), digests: map[string]string{}}
	if f.entry.PublishedAt == nil || (f.entry.Version == version.BaselineFRP && r.Prerelease) {
		f.failure = failureOf(invalidUpstream())
		return f
	}
	if f.entry.Support == "blocked" {
		return f
	}
	names := map[string]string{}
	for _, a := range r.Assets {
		if _, exists := names[a.Name]; a.Name == "" || exists {
			f.failure = failureOf(invalidUpstream())
			return f
		}
		names[a.Name] = a.Digest
	}
	wanted := map[string]string{}
	for _, arch := range linuxArches {
		name := archiveName(f.entry.Version, arch)
		if digest, ok := names[name]; ok {
			wanted[name] = arch
			if digest != "" {
				sum, ok := strings.CutPrefix(digest, "sha256:")
				if !ok || !validSum(sum) {
					f.failure = failureOf(invalidUpstream())
					return f
				}
				f.digests[arch] = sum
			}
		}
	}
	if _, ok := names[checksumName]; len(wanted) == 0 || !ok {
		f.failure = failureOf(invalidUpstream())
		return f
	}
	body, _, _, err := m.getOfficial(ctx, downloadURL(f.entry.Version, checksumName), maxChecksumBody, refreshState{})
	if err == nil {
		f.assets, err = parseChecksums(body, wanted)
	}
	if err != nil {
		f.failure = failureOf(err)
		return f
	}
	for arch, digest := range f.digests {
		if digest != f.assets[arch] {
			f.failure = failureOf(invalidUpstream())
			break
		}
	}
	return f
}

func parseChecksums(body []byte, wanted map[string]string) (map[string]string, error) {
	result := map[string]string{}
	scan := bufio.NewScanner(bytes.NewReader(body))
	for scan.Scan() {
		cols := strings.Fields(scan.Text())
		if len(cols) == 0 {
			continue
		}
		if len(cols) != 2 {
			return nil, invalidUpstream()
		}
		sum, err := hex.DecodeString(cols[0])
		if err != nil || len(sum) != 32 {
			return nil, invalidUpstream()
		}
		if arch, ok := wanted[strings.TrimPrefix(cols[1], "*")]; ok {
			if result[arch] != "" {
				return nil, invalidUpstream()
			}
			result[arch] = strings.ToLower(cols[0])
		}
	}
	if scan.Err() != nil || len(result) != len(wanted) {
		return nil, invalidUpstream()
	}
	return result, nil
}

func (m *Module) refresh(ctx context.Context, manual bool) (refreshState, error) {
	if !m.refreshMu.TryLock() {
		s, err := m.refreshState(ctx)
		if err == nil && manual {
			err = apierr.Conflict("release_refresh_in_progress", "正在刷新 frp 版本，可继续查看现有缓存")
		}
		return s, err
	}
	defer m.refreshMu.Unlock()
	s, err := m.refreshState(ctx)
	if err != nil {
		return s, err
	}
	now := m.now()
	if store.Millis(now) < s.retryAt || (!manual && s.status == "fresh" && store.Millis(now)-s.succeeded.Int64 < refreshInterval.Milliseconds()) {
		switch s.status {
		case "rate_limited", "unavailable", "invalid_response":
			return s, s.upstreamError()
		default:
			return s, nil
		}
	}
	// 先登记冷却，再访问上游。客户端取消或进程中断都不能绕过限速。
	s.retryAt = store.Millis(now.Add(time.Minute))
	if err := s.save(ctx, m.DB); err != nil {
		return s, err
	}
	workParent := ctx
	if manual {
		workParent = context.WithoutCancel(ctx)
	}
	workCtx, stop := context.WithTimeout(workParent, 50*time.Second)
	defer stop()
	requestCtx, cancel := context.WithTimeout(workCtx, 45*time.Second)
	items, headers, code, err := m.fetchCatalog(requestCtx, s)
	cancel()
	if err != nil {
		f := failureOf(err)
		s = s.backoff(m.now(), f.status, f.retryAt)
		if err := s.save(workCtx, m.DB); err != nil {
			return s, err
		}
		return s, s.upstreamError()
	}
	before := s
	var changed, invalid []string
	err = m.DB.Tx(workCtx, func(tx *sql.Tx) error {
		var partial bool
		var retryAt int64
		for _, f := range items {
			if f.failure != nil {
				if f.failure.status == "invalid_response" {
					invalid = append(invalid, f.entry.Version)
				}
				partial = true
				retryAt = max(retryAt, f.failure.retryAt)
			}
			checksumChanged, err := m.saveRelease(workCtx, tx, f)
			if err != nil {
				return err
			}
			if checksumChanged {
				changed = append(changed, f.entry.Version)
			}
		}
		s.hasCatalog = true
		if partial {
			// 下一次不可 304：补齐当前窗口的坏版本，不影响本次已通过验证的版本。
			s.etag, s.modified = "", ""
			s = s.backoff(m.now(), "partial_refresh", retryAt)
		} else {
			if code != http.StatusNotModified {
				s.etag, s.modified = "", ""
				if etag := headers.Get("ETag"); len(etag) <= 256 && strings.HasSuffix(etag, `"`) {
					s.etag = etag
				}
				if date, err := http.ParseTime(headers.Get("Last-Modified")); err == nil {
					s.modified = date.UTC().Format(http.TimeFormat)
				}
			}
			now := m.now()
			s.status, s.failures, s.succeeded, s.retryAt = "fresh", 0, sql.NullInt64{Valid: true, Int64: store.Millis(now)}, store.Millis(now.Add(time.Minute))
		}
		return s.save(workCtx, tx)
	})
	if err != nil {
		return before, err
	}
	for _, v := range invalid {
		m.Log.Warn("frp 发布元数据无效，未替换已验证资产", "version", v)
	}
	for _, v := range changed {
		status := "blocked"
		if v == minimumFRP {
			status = "baseline"
		}
		m.Log.Warn("frp 官方校验值变化，继续使用固定校验值", "version", v, "support", status)
		if m.Bus != nil {
			m.Bus.Publish(ReleaseChecksumChanged, v, map[string]string{"version": v, "support": status, "reason": "checksum_changed"})
		}
	}
	return s, nil
}

func (m *Module) saveRelease(ctx context.Context, tx *sql.Tx, f fetchedRelease) (bool, error) {
	e := f.entry
	baseline := e.Version == minimumFRP
	if baseline {
		e.Prerelease, e.Support = false, "baseline"
	}
	var published any
	if e.PublishedAt != nil {
		published = store.Millis(*e.PublishedAt)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO frp_releases(version,published_at,prerelease,support,notes_url,fetched_at) VALUES(?,?,?,?,?,?)
		ON CONFLICT(version) DO UPDATE SET published_at=COALESCE(excluded.published_at,frp_releases.published_at),
		prerelease=excluded.prerelease,support=CASE WHEN NOT ? AND EXISTS(SELECT 1 FROM frp_release_issues i WHERE i.version=excluded.version AND i.reason='checksum_changed')
			THEN 'blocked' ELSE excluded.support END, notes_url=excluded.notes_url, fetched_at=excluded.fetched_at WHERE ?`,
		e.Version, published, e.Prerelease, e.Support, e.NotesURL, store.Millis(m.now()), baseline, f.failure == nil)
	if err != nil {
		return false, err
	}
	var oldIssue string
	err = tx.QueryRowContext(ctx, `SELECT reason FROM frp_release_issues WHERE version=?`, e.Version).Scan(&oldIssue)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if !baseline && oldIssue == "checksum_changed" {
		return false, nil
	} // 永久隔离；上游恢复旧值也不会自动解除。
	mismatch := false
	for _, arch := range linuxArches {
		sum, digest := f.assets[arch], f.digests[arch]
		if sum == "" && digest == "" {
			continue
		}
		var pinned string
		if baseline {
			if a, ok := m.baselineAsset("linux", arch); ok {
				pinned = a.SHA256
			}
		} else {
			err := tx.QueryRowContext(ctx, `SELECT sha256 FROM frp_release_assets WHERE version=? AND os='linux' AND arch=?`, e.Version, arch).Scan(&pinned)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return false, err
			}
		}
		if pinned != "" && ((sum != "" && sum != pinned) || (digest != "" && digest != pinned)) {
			mismatch = true
		}
	}
	if mismatch {
		if oldIssue == "checksum_changed" {
			return false, nil
		}
		if !baseline {
			if _, err := tx.ExecContext(ctx, `UPDATE frp_releases SET support='blocked' WHERE version=?`, e.Version); err != nil {
				return false, err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO frp_release_issues(version,reason) VALUES(?,'checksum_changed') ON CONFLICT(version) DO UPDATE SET reason=excluded.reason`, e.Version); err != nil {
			return false, err
		}
		if m.Audit != nil {
			if err := m.Audit.Record(ctx, tx, auth.AuditEntry{Actor: "system", Action: "release.checksum_changed", TargetType: "release", TargetID: e.Version, Detail: map[string]any{"version": e.Version}}); err != nil {
				return false, err
			}
		}
		return true, nil
	}
	if f.failure != nil {
		if f.failure.status == "invalid_response" && !baseline {
			// 只有从未成功验证过资产的版本才因元数据异常标为不可安装。
			_, err := tx.ExecContext(ctx, `INSERT INTO frp_release_issues(version,reason)
				SELECT ?,'invalid_release' WHERE NOT EXISTS (SELECT 1 FROM frp_release_assets WHERE version=?)
				ON CONFLICT(version) DO UPDATE SET reason=excluded.reason`, e.Version, e.Version)
			return false, err
		}
		// 对临时传输问题保留可用缓存；未曾验证的版本没有可安装资产。
		return false, nil
	}
	if baseline && oldIssue == "checksum_changed" {
		// 只有重新验证通过的内置平台才能清除基准版的警告。
		verified := false
		for arch := range f.assets {
			if _, ok := m.baselineAsset("linux", arch); ok {
				verified = true
			}
		}
		if !verified {
			return false, nil
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM frp_release_issues WHERE version=?`, e.Version); err != nil {
		return false, err
	}
	for arch, sum := range f.assets {
		if e.Version == version.BaselineFRP {
			if pinned, ok := m.baselineAsset("linux", arch); !ok || pinned.SHA256 != sum {
				continue
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO frp_release_assets(version,os,arch,file_name,sha256) VALUES(?,'linux',?,?,?) ON CONFLICT(version,os,arch) DO NOTHING`, e.Version, arch, archiveName(e.Version, arch), sum); err != nil {
			return false, err
		}
	}
	return false, nil
}

func (m *Module) refreshLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		state, err := m.refresh(ctx, false)
		if err != nil && ctx.Err() == nil {
			m.Log.Warn("无法刷新 frp 版本，现有缓存未替换", "status", state.status)
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

func (m *Module) refreshReleases(w http.ResponseWriter, r *http.Request) error {
	state, err := m.refresh(r.Context(), true)
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		if wait := state.retryAt - store.Millis(m.now()); wait > 0 {
			w.Header().Set("Retry-After", strconv.FormatInt((wait+999)/1000, 10))
		}
		return err
	}
	return m.listReleases(w, r)
}
