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

type refreshState struct {
	etag, modified, status string
	succeeded              sql.NullInt64
	retryAt                int64
}

func (m *Module) refreshState(ctx context.Context) (refreshState, error) {
	s := refreshState{status: "empty"}
	err := m.DB.QueryRowContext(ctx, `SELECT etag,last_modified,status,succeeded_at,retry_at FROM frp_release_refresh WHERE id=1`).
		Scan(&s.etag, &s.modified, &s.status, &s.succeeded, &s.retryAt)
	if errors.Is(err, sql.ErrNoRows) {
		return s, nil
	}
	return s, err
}

func (s refreshState) save(ctx context.Context, q store.Querier) error {
	_, err := q.ExecContext(ctx, `INSERT INTO frp_release_refresh(id,etag,last_modified,status,succeeded_at,retry_at) VALUES(1,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET etag=excluded.etag,last_modified=excluded.last_modified,status=excluded.status,
		succeeded_at=excluded.succeeded_at,retry_at=excluded.retry_at`, s.etag, s.modified, s.status, s.succeeded, s.retryAt)
	return err
}

func (s refreshState) headers(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frp-Release-Status", s.status)
	if t := nullableTime(s.succeeded); t != nil {
		w.Header().Set("X-Frp-Release-Last-Success", t.Format(time.RFC3339))
	}
	if s.status != "fresh" && s.retryAt > store.Millis(time.Now()) {
		w.Header().Set("Retry-After", strconv.FormatInt((s.retryAt-store.Millis(time.Now())+999)/1000, 10))
	}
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
		return nil, nil, 0, &upstreamFailure{status: "rate_limited", retryAt: limitRetry(res.Header, time.Now())}
	case http.StatusForbidden:
		if res.Header.Get("X-RateLimit-Remaining") == "0" || res.Header.Get("Retry-After") != "" {
			return nil, nil, 0, &upstreamFailure{status: "rate_limited", retryAt: limitRetry(res.Header, time.Now())}
		}
		// GitHub 也会以 403 报告次级限制，未必附带 Retry-After。
		return nil, nil, 0, &upstreamFailure{status: "unavailable", retryAt: limitRetry(res.Header, time.Now())}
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
		Name string `json:"name"`
	} `json:"assets"`
}

type fetchedRelease struct {
	entry  releaseEntry
	assets map[string]string // arch -> SHA256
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
	result := []fetchedRelease{}
	for _, r := range page {
		if r.Draft || !strings.HasPrefix(r.Tag, "v") || !validVersion(r.Tag[1:]) {
			continue
		}
		if seen[r.Tag[1:]] {
			return nil, nil, 0, invalidUpstream()
		}
		item, err := m.fetchRelease(ctx, r)
		if err != nil {
			return nil, nil, 0, err
		}
		seen[item.entry.Version] = true
		result = append(result, item)
	}
	if len(result) == 0 {
		return nil, nil, 0, invalidUpstream()
	}
	if !seen[version.BaselineFRP] {
		// 首次启动时即使基准版已移出最新窗口也能正常部署；已有基准缓存不重复查询。
		var hasBaseline bool
		err := m.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM frp_release_assets WHERE version=?)`, version.BaselineFRP).Scan(&hasBaseline)
		if err != nil {
			return nil, nil, 0, err
		}
		if !hasBaseline {
			raw, _, _, err := m.getOfficial(ctx, releaseAPI+"/tags/v"+version.BaselineFRP, maxReleaseBody, refreshState{})
			if err != nil {
				return nil, nil, 0, err
			}
			var baseline githubRelease
			if json.Unmarshal(raw, &baseline) != nil || baseline.Tag != "v"+version.BaselineFRP || baseline.Draft || baseline.Prerelease {
				return nil, nil, 0, invalidUpstream()
			}
			item, err := m.fetchRelease(ctx, baseline)
			if err != nil {
				return nil, nil, 0, err
			}
			result = append(result, item)
		}
	}
	return result, headers, code, nil
}

func (m *Module) fetchRelease(ctx context.Context, r githubRelease) (fetchedRelease, error) {
	v := r.Tag[1:]
	pre := r.Prerelease || strings.Contains(v, "-")
	if r.PublishedAt.IsZero() {
		return fetchedRelease{}, invalidUpstream()
	}
	f := fetchedRelease{entry: releaseEntry{Version: v, Support: support(v, pre), Prerelease: pre, NotesURL: githubReleases + "/tag/" + r.Tag, PublishedAt: &r.PublishedAt}}
	if f.entry.Support == "blocked" {
		return f, nil
	}
	names := map[string]bool{}
	for _, a := range r.Assets {
		if a.Name == "" || names[a.Name] {
			return fetchedRelease{}, invalidUpstream()
		}
		names[a.Name] = true
	}
	wanted := map[string]string{}
	for _, arch := range linuxArches {
		if name := archiveName(v, arch); names[name] {
			wanted[name] = arch
		}
	}
	if len(wanted) == 0 || !names[checksumName] {
		return fetchedRelease{}, invalidUpstream()
	}
	body, _, _, err := m.getOfficial(ctx, downloadURL(v, checksumName), maxChecksumBody, refreshState{})
	if err != nil {
		return fetchedRelease{}, err
	}
	f.assets, err = parseChecksums(body, wanted)
	return f, err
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
	// 定时刷新与多个手动请求共享一次上游调用。忙时直接显示缓存当前状态。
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
	now := store.Millis(time.Now())
	if now < s.retryAt || (!manual && s.status == "fresh" && now-s.succeeded.Int64 < refreshInterval.Milliseconds()) {
		if s.status != "fresh" {
			return s, s.upstreamError()
		}
		return s, nil
	}
	requestCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	items, headers, code, err := m.fetchCatalog(requestCtx, s)
	if err != nil {
		if ctx.Err() != nil {
			return s, ctx.Err()
		}
		var upstream *upstreamFailure
		if !errors.As(err, &upstream) {
			return s, err
		}
		s.status, s.retryAt = upstream.status, upstream.retryAt
		if s.retryAt == 0 {
			s.retryAt = store.Millis(time.Now().Add(time.Minute))
		}
		if err := s.save(ctx, m.DB); err != nil {
			return s, err
		}
		return s, s.upstreamError()
	}
	before := s
	if code != http.StatusNotModified {
		s.etag, s.modified = "", ""
		if etag := headers.Get("ETag"); len(etag) <= 256 && strings.HasSuffix(etag, `"`) {
			s.etag = etag
		}
		if date, err := http.ParseTime(headers.Get("Last-Modified")); err == nil {
			s.modified = date.UTC().Format(http.TimeFormat)
		}
	}
	s.status, s.succeeded, s.retryAt = "fresh", sql.NullInt64{Valid: true, Int64: store.Millis(time.Now())}, store.Millis(time.Now().Add(15*time.Second))
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		for _, f := range items {
			e := f.entry
			_, err := tx.ExecContext(ctx, `INSERT INTO frp_releases(version,published_at,prerelease,support,notes_url,fetched_at) VALUES(?,?,?,?,?,?)
				ON CONFLICT(version) DO UPDATE SET published_at=excluded.published_at,prerelease=excluded.prerelease,
				support=excluded.support,notes_url=excluded.notes_url,fetched_at=excluded.fetched_at`,
				e.Version, store.Millis(*e.PublishedAt), e.Prerelease, e.Support, e.NotesURL, s.succeeded.Int64)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM frp_release_assets WHERE version=?`, e.Version); err != nil {
				return err
			}
			for arch, sum := range f.assets {
				if _, err := tx.ExecContext(ctx, `INSERT INTO frp_release_assets(version,os,arch,file_name,sha256) VALUES(?,'linux',?,?,?)`, e.Version, arch, archiveName(e.Version, arch), sum); err != nil {
					return err
				}
			}
		}
		return s.save(ctx, tx)
	})
	if err != nil {
		return before, err
	}
	return s, nil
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
		state.headers(w)
		return err
	}
	return m.listReleases(w, r)
}
