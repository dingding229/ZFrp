package release

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/store"
	"github.com/dingding229/ZFrp/backend/internal/version"
)

const (
	minimumFRP = version.BaselineFRP
	// 其他通过兼容性验证的正式版本可加入 testedFRP。
	githubReleases = "https://github.com/fatedier/frp/releases"
)

var (
	testedFRP      = map[string]bool{}
	versionPattern = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})(-[0-9A-Za-z][0-9A-Za-z.]*)?$`)
	linuxArches    = []string{"amd64", "arm", "arm64", "loong64", "mips", "mips64", "mips64le", "mipsle", "riscv64"}
)

type releaseEntry struct {
	Version     string     `json:"version"`
	Support     string     `json:"support"`
	Prerelease  bool       `json:"prerelease"`
	PublishedAt *time.Time `json:"published_at"`
	NotesURL    string     `json:"notes_url"`
	Platforms   []string   `json:"platforms"`
}

func validVersion(v string) bool { return len(v) <= 64 && versionPattern.MatchString(v) }

func versionParts(v string) ([3]int, string) {
	core, suffix, _ := strings.Cut(v, "-")
	var parts [3]int
	for i, s := range strings.SplitN(core, ".", 3) {
		parts[i], _ = strconv.Atoi(s)
	}
	return parts, suffix
}

func compareVersions(a, b string) int {
	x, xPre := versionParts(a)
	y, yPre := versionParts(b)
	for i := range x {
		if x[i] != y[i] {
			return x[i] - y[i]
		}
	}
	if xPre == "" && yPre != "" {
		return 1
	}
	if yPre == "" && xPre != "" {
		return -1
	}
	xs, ys := strings.Split(xPre, "."), strings.Split(yPre, ".")
	for i := range min(len(xs), len(ys)) {
		xi, yi := strings.TrimLeft(xs[i], "0"), strings.TrimLeft(ys[i], "0")
		xn, yn := numeric(xs[i]), numeric(ys[i])
		switch {
		case xn && yn:
			if len(xi) != len(yi) {
				return len(xi) - len(yi)
			}
			if c := strings.Compare(xi, yi); c != 0 {
				return c
			}
		case xn:
			return -1
		case yn:
			return 1
		default:
			if c := strings.Compare(xs[i], ys[i]); c != 0 {
				return c
			}
		}
	}
	return len(xs) - len(ys)
}

func numeric(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }

func support(v string, pre bool) string {
	switch {
	case !validVersion(v) || compareVersions(v, minimumFRP) < 0:
		return "blocked"
	case pre:
		return "untested"
	case v == version.BaselineFRP:
		return "baseline"
	case testedFRP[v]:
		return "tested"
	default:
		return "untested"
	}
}

func downloadURL(v, name string) string { return githubReleases + "/download/v" + v + "/" + name }

func archiveName(v, arch string) string { return fmt.Sprintf("frp_%s_linux_%s.tar.gz", v, arch) }

func validSum(sum string) bool {
	raw, err := hex.DecodeString(sum)
	return err == nil && len(raw) == 32 && strings.ToLower(sum) == sum
}

func assetUnavailable() error {
	return apierr.Conflict("asset_unavailable", "找不到此版本和平台可安装的官方文件及校验值")
}

func (m *Module) baselineAsset(os, arch string) (protocol.Asset, bool) {
	if m.Baseline == nil || os != "linux" || !slices.Contains(linuxArches, arch) {
		return protocol.Asset{}, false
	}
	a, ok := m.Baseline(version.BaselineFRP, os, arch)
	return a, ok && a.Version == version.BaselineFRP && a.FileName == archiveName(a.Version, arch) &&
		a.URL == downloadURL(a.Version, a.FileName) && validSum(a.SHA256)
}

func catalogPolicy(ctx context.Context, q store.Querier, v string) (string, string, error) {
	var prerelease bool
	var issue string
	err := q.QueryRowContext(ctx, `SELECT r.prerelease,COALESCE(i.reason,'') FROM frp_releases r LEFT JOIN frp_release_issues i USING(version) WHERE r.version=?`, v).Scan(&prerelease, &issue)
	if errors.Is(err, sql.ErrNoRows) {
		if v == version.BaselineFRP {
			return "baseline", "", nil
		}
		return "blocked", "", nil
	}
	if err != nil {
		return "", "", err
	}
	if v == version.BaselineFRP {
		return "baseline", "", nil
	}
	if issue != "" {
		return "blocked", issue, nil
	}
	return support(v, prerelease), issue, nil
}

// ResolveAsset 读取事务快照里的官方资产，不访问上游，也不改写为镜像 URL。
func (m *Module) ResolveAsset(ctx context.Context, q store.Querier, v, os, arch string) (protocol.Asset, error) {
	return m.resolveAsset(ctx, q, v, os, arch, false)
}

func (m *Module) resolveAsset(ctx context.Context, q store.Querier, v, os, arch string, current bool) (protocol.Asset, error) {
	if !validVersion(v) || compareVersions(v, minimumFRP) < 0 || os != "linux" || !slices.Contains(linuxArches, arch) {
		return protocol.Asset{}, assetUnavailable()
	}
	policy, issue, err := catalogPolicy(ctx, q, v)
	if err != nil {
		return protocol.Asset{}, err
	}
	if issue == "checksum_changed" && !current {
		return protocol.Asset{}, apierr.Conflict("release_checksum_changed", "此版本的官方校验值发生变化，已禁止安装")
	}
	if policy == "blocked" && !(current && issue == "checksum_changed") {
		return protocol.Asset{}, assetUnavailable()
	}
	if v == version.BaselineFRP {
		if m.Baseline == nil {
			return protocol.Asset{}, apierr.NotImplemented("release.baseline_assets")
		}
		if a, ok := m.baselineAsset(os, arch); ok {
			return a, nil
		}
		return protocol.Asset{}, assetUnavailable()
	}
	a := protocol.Asset{Version: v}
	err = q.QueryRowContext(ctx, `SELECT file_name,sha256 FROM frp_release_assets WHERE version=? AND os=? AND arch=?`, v, os, arch).Scan(&a.FileName, &a.SHA256)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (a.FileName != archiveName(v, arch) || !validSum(a.SHA256))) {
		return protocol.Asset{}, assetUnavailable()
	}
	if err != nil {
		return protocol.Asset{}, err
	}
	a.URL = downloadURL(v, a.FileName)
	return a, nil
}

// Resolve 供新安装使用，只读官方缓存或内置基准值，不访问上游。
func (m *Module) Resolve(ctx context.Context, v, os, arch string) (protocol.Asset, error) {
	return m.resolve(ctx, v, os, arch, false)
}

// ResolveForCurrent 仅供普通配置下发；调用方必须确认该实例正在运行同一版本，
// 且其校验值与固定值一致。此路径不允许新安装或切换版本。
func (m *Module) ResolveForCurrent(ctx context.Context, v, os, arch string) (protocol.Asset, error) {
	return m.resolve(ctx, v, os, arch, true)
}

func (m *Module) resolve(ctx context.Context, v, os, arch string, current bool) (protocol.Asset, error) {
	a, err := m.resolveAsset(ctx, m.DB, v, os, arch, current)
	if err != nil {
		return a, err
	}
	return m.withMirror(ctx, m.DB, a)
}

// ResolveUpgrade 读取事务内固定的官方资产，并按设置加上设备使用的下载镜像。
func (m *Module) ResolveUpgrade(ctx context.Context, q store.Querier, v, os, arch string) (protocol.Asset, error) {
	a, err := m.ResolveAsset(ctx, q, v, os, arch)
	if err != nil {
		return a, err
	}
	return m.withMirror(ctx, q, a)
}

func (m *Module) withMirror(ctx context.Context, q store.Querier, a protocol.Asset) (protocol.Asset, error) {
	if m.Settings != nil {
		s, err := m.Settings.GetFrom(ctx, q)
		if err != nil && apierr.From(err).Status != http.StatusNotImplemented {
			return protocol.Asset{}, err
		}
		if err == nil && s.FRPDownloadMirror != "" {
			// 镜像仅作为 agent 下载地址的前缀；面板永不访问镜像。
			u, err := url.Parse(s.FRPDownloadMirror)
			if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
				return protocol.Asset{}, apierr.Conflict("invalid_download_mirror", "frp 下载镜像前缀必须是无凭证、查询或片段的 HTTP(S) 地址")
			}
			a.URL = strings.TrimRight(u.String(), "/") + "/" + a.URL
		}
	}
	return a, nil
}

func (m *Module) catalog(ctx context.Context) ([]releaseEntry, error) {
	rows, err := m.DB.QueryContext(ctx, `SELECT r.version, r.published_at, r.prerelease, r.notes_url, a.os, a.arch, COALESCE(i.reason,'')
		FROM frp_releases r LEFT JOIN frp_release_assets a USING(version) LEFT JOIN frp_release_issues i USING(version)
		ORDER BY r.version, a.os, a.arch`)
	if err != nil {
		return nil, err
	}
	items := []releaseEntry{}
	seen := map[string]bool{}
	for rows.Next() {
		var e releaseEntry
		var published sql.NullInt64
		var os, arch sql.NullString
		var issue string
		if err := rows.Scan(&e.Version, &published, &e.Prerelease, &e.NotesURL, &os, &arch, &issue); err != nil {
			rows.Close()
			return nil, err
		}
		if !seen[e.Version] {
			e.Support = support(e.Version, e.Prerelease)
			if e.Version == version.BaselineFRP {
				e.Support = "baseline"
			} else if issue != "" {
				e.Support = "blocked"
			}
			e.PublishedAt = nullableTime(published)
			e.Platforms = []string{}
			seen[e.Version] = true
			items = append(items, e)
		}
		if i := len(items) - 1; os.Valid && e.Version != version.BaselineFRP && items[i].Support != "blocked" {
			items[i].Platforms = append(items[i].Platforms, os.String+"/"+arch.String)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !seen[version.BaselineFRP] {
		items = append(items, releaseEntry{Version: version.BaselineFRP, Support: "baseline", NotesURL: githubReleases + "/tag/v" + version.BaselineFRP, Platforms: []string{}})
		seen[version.BaselineFRP] = true
	}
	for i := range items {
		if items[i].Version != version.BaselineFRP || items[i].Support == "blocked" {
			continue
		}
		for _, arch := range linuxArches {
			if _, ok := m.baselineAsset("linux", arch); ok {
				items[i].Platforms = append(items[i].Platforms, "linux/"+arch)
			}
		}
	}
	// 旧版本可能已不在 GitHub 当前窗口，但设备上仍在运行。
	running, err := m.DB.QueryContext(ctx, `SELECT DISTINCT actual_version FROM instances WHERE actual_version<>''`)
	if err != nil {
		return nil, err
	}
	defer running.Close()
	for running.Next() {
		var v string
		if err := running.Scan(&v); err != nil {
			return nil, err
		}
		if !seen[v] && validVersion(v) {
			items = append(items, releaseEntry{Version: v, Support: support(v, strings.Contains(v, "-")), Prerelease: strings.Contains(v, "-"), Platforms: []string{}})
		}
	}
	if err := running.Err(); err != nil {
		return nil, err
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Prerelease != items[j].Prerelease {
			return !items[i].Prerelease
		}
		if c := compareVersions(items[i].Version, items[j].Version); c != 0 {
			return c > 0
		}
		return items[i].Version > items[j].Version
	})
	return items, nil
}

func nullableTime(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := store.FromMillis(v.Int64)
	return &t
}

func (m *Module) listReleases(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	state, err := m.refreshState(ctx)
	if err != nil {
		return err
	}
	items, err := m.catalog(ctx)
	if err != nil {
		return err
	}
	var quarantined bool
	if err := m.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM frp_release_issues WHERE reason='checksum_changed' AND version<>?)`, minimumFRP).Scan(&quarantined); err != nil {
		return err
	}
	reason := state.errorReason()
	if reason == "" && quarantined {
		reason = "checksum_changed"
	}
	status := "stale"
	if !state.hasCatalog {
		status = "empty"
	} else if reason == "" && state.succeeded.Valid && store.Millis(m.now())-state.succeeded.Int64 < refreshInterval.Milliseconds() {
		status = "fresh"
	}
	var failure *string
	if reason != "" {
		failure = &reason
	}
	w.Header().Set("Cache-Control", "no-store")
	return httpapi.WriteJSON(w, http.StatusOK, releaseResponse{items, status, nullableTime(state.succeeded), failure})
}

type releaseResponse struct {
	Items         []releaseEntry `json:"items"`
	CacheStatus   string         `json:"cache_status"`
	LastSuccessAt *time.Time     `json:"last_success_at"`
	ErrorReason   *string        `json:"error_reason"`
}
