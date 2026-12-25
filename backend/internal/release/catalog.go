package release

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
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

func findAsset(ctx context.Context, q store.Querier, v, os, arch string) (protocol.Asset, error) {
	var a protocol.Asset
	var pre bool
	err := q.QueryRowContext(ctx, `SELECT a.file_name, a.sha256, r.prerelease
		FROM frp_release_assets a JOIN frp_releases r USING(version)
		WHERE r.version=? AND a.os=? AND a.arch=?`, v, os, arch).Scan(&a.FileName, &a.SHA256, &pre)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && support(v, pre) == "blocked") {
		return protocol.Asset{}, apierr.Conflict("asset_unavailable", "找不到此版本和平台可安装的官方文件及校验值")
	}
	if err != nil {
		return protocol.Asset{}, err
	}
	a.Version, a.URL = v, downloadURL(v, a.FileName)
	return a, nil
}

// Resolve 只从缓存读取；不会在部署或数据库写事务中访问上游。
func (m *Module) Resolve(ctx context.Context, v, os, arch string) (protocol.Asset, error) {
	a, err := findAsset(ctx, m.DB, v, os, arch)
	if err != nil {
		return a, err
	}
	if m.Settings != nil {
		s, err := m.Settings.Get(ctx)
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
	rows, err := m.DB.QueryContext(ctx, `SELECT r.version, r.published_at, r.prerelease, r.notes_url, a.os, a.arch
		FROM frp_releases r LEFT JOIN frp_release_assets a USING(version)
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
		if err := rows.Scan(&e.Version, &published, &e.Prerelease, &e.NotesURL, &os, &arch); err != nil {
			rows.Close()
			return nil, err
		}
		if !seen[e.Version] {
			e.Support = support(e.Version, e.Prerelease)
			e.PublishedAt = nullableTime(published)
			e.Platforms = []string{}
			seen[e.Version] = true
			items = append(items, e)
		}
		if os.Valid && support(e.Version, e.Prerelease) != "blocked" {
			i := len(items) - 1
			items[i].Platforms = append(items[i].Platforms, os.String+"/"+arch.String)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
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
			items = append(items, releaseEntry{Version: v, Support: "blocked", Prerelease: strings.Contains(v, "-"), Platforms: []string{}})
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
	state.headers(w)
	return httpapi.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}
