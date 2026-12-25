// Package frpbin 下载、校验并存放各版本的官方 frp 程序。
package frpbin

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

const (
	maxArchive      = 200 << 20
	maxBinary       = 200 << 20
	downloadTimeout = 15 * time.Minute
	manifestName    = "manifest.json"
	tmpPrefix       = ".tmp-"
)

var (
	versionPattern = regexp.MustCompile(`^\d+\.\d+\.\d+(-[0-9A-Za-z][0-9A-Za-z.]*)?$`)
	binaries       = []string{string(protocol.KindFRPS), string(protocol.KindFRPC)}
)

// ValidVersion 判断版本号格式，不带 v 前缀。版本号会用作目录名，因此必须先检查。
func ValidVersion(v string) bool { return len(v) <= 64 && versionPattern.MatchString(v) }

// Store 管理 <状态目录>/versions。
type Store struct {
	dir    string
	client *http.Client
	slot   chan struct{} // 同一时间只下载一个文件
}

// manifest 记录安装时的校验值，用来发现之后的损坏或篡改。
type manifest struct {
	ArchiveSHA256 string            `json:"archive_sha256"`
	Files         map[string]string `json:"files"`
}

// New 创建存储并清理上次中断留下的临时文件。client 为空时使用默认设置。
func New(dir string, client *http.Client) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	stale, err := filepath.Glob(filepath.Join(dir, tmpPrefix+"*"))
	if err != nil {
		return nil, err
	}
	for _, p := range stale {
		if err := os.RemoveAll(p); err != nil {
			return nil, err
		}
	}
	if client == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.ResponseHeaderTimeout = 30 * time.Second
		client = &http.Client{Transport: t}
	}
	return &Store{dir: dir, client: client, slot: make(chan struct{}, 1)}, nil
}

// Path 返回某版本程序的路径，不检查是否存在。
func (s *Store) Path(version string, kind protocol.Kind) string {
	return filepath.Join(s.dir, version, string(kind))
}

// Ensure 保证该版本已安装且内容正确，需要下载时先调用 onDownload。
// 下载内容的 SHA256 与 a 不符时不会解压，也不影响已安装的版本。
func (s *Store) Ensure(ctx context.Context, a protocol.Asset, onDownload func()) *protocol.Error {
	if !ValidVersion(a.Version) {
		return fail(protocol.ErrInvalid, "frp 版本号无效")
	}
	if b, err := hex.DecodeString(a.SHA256); err != nil || len(b) != sha256.Size {
		return fail(protocol.ErrInvalid, "缺少有效的 frp 校验值")
	}
	select {
	case s.slot <- struct{}{}:
		defer func() { <-s.slot }()
	case <-ctx.Done():
		return fail(protocol.ErrDownloadFailed, "下载已取消")
	}
	if s.installed(a) {
		return nil
	}
	if onDownload != nil {
		onDownload()
	}
	return s.install(ctx, a)
}

func (s *Store) installed(a protocol.Asset) bool {
	dir := filepath.Join(s.dir, a.Version)
	raw, err := os.ReadFile(filepath.Join(dir, manifestName))
	if err != nil {
		return false
	}
	var m manifest
	if json.Unmarshal(raw, &m) != nil || !strings.EqualFold(m.ArchiveSHA256, a.SHA256) {
		return false
	}
	for _, name := range binaries {
		sum, err := fileSum(filepath.Join(dir, name))
		if err != nil || sum != m.Files[name] {
			return false
		}
	}
	return true
}

func (s *Store) install(ctx context.Context, a protocol.Asset) *protocol.Error {
	tmp, err := os.MkdirTemp(s.dir, tmpPrefix)
	if err != nil {
		return fail(protocol.ErrInternal, "创建临时目录: "+err.Error())
	}
	defer os.RemoveAll(tmp)

	archive := filepath.Join(tmp, "archive")
	sum, err := s.download(ctx, a.URL, archive)
	if err != nil {
		return fail(protocol.ErrDownloadFailed, "下载 frp 失败: "+err.Error())
	}
	if !strings.EqualFold(sum, a.SHA256) {
		return fail(protocol.ErrChecksumMismatch, fmt.Sprintf("%s 的 SHA256 与官方不符，已拒绝安装（实际 %s）", a.FileName, sum))
	}

	out := filepath.Join(tmp, "out")
	files, err := extract(archive, out)
	if err != nil {
		return fail(protocol.ErrDownloadFailed, "解压 frp 失败: "+err.Error())
	}
	raw, err := json.Marshal(manifest{ArchiveSHA256: strings.ToLower(a.SHA256), Files: files})
	if err == nil {
		err = writeSynced(filepath.Join(out, manifestName), strings.NewReader(string(raw)), 0o600)
	}
	if err == nil {
		err = s.replace(tmp, out, filepath.Join(s.dir, a.Version))
	}
	if err != nil {
		return fail(protocol.ErrInternal, "保存 frp 程序: "+err.Error())
	}
	return nil
}

// replace 用 src 替换 dst。旧目录移入 tmp 后由调用方删除；正在运行的旧程序不受影响。
func (s *Store) replace(tmp, src, dst string) error {
	if err := os.Rename(dst, filepath.Join(tmp, "old")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(src, dst); err != nil {
		return err
	}
	return syncDir(s.dir)
}

func (s *Store) download(ctx context.Context, rawURL, dst string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", errors.New("下载地址无效")
	}
	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "zfrp-agent")
	resp, err := s.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("服务器返回 %s", resp.Status)
	}
	h := sha256.New()
	limited := &io.LimitedReader{R: resp.Body, N: maxArchive + 1}
	if err := writeSynced(dst, io.TeeReader(limited, h), 0o600); err != nil {
		return "", err
	}
	if limited.N <= 0 {
		return "", errors.New("文件过大")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// extract 只取出 <目录>/frps 与 <目录>/frpc，遇到越界路径或链接时整体拒绝。
func extract(archive, dst string) (map[string]string, error) {
	f, err := os.Open(archive)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	if err := os.Mkdir(dst, 0o700); err != nil {
		return nil, err
	}
	sums := map[string]string{}
	for tr := tar.NewReader(gz); ; {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if !filepath.IsLocal(h.Name) || strings.Contains(h.Name, `\`) {
			return nil, fmt.Errorf("压缩包含越界路径 %q", h.Name)
		}
		switch h.Typeflag {
		case tar.TypeDir, tar.TypeXGlobalHeader:
			continue
		case tar.TypeReg:
		default:
			return nil, fmt.Errorf("压缩包含不允许的文件类型 %q", h.Name)
		}
		dir, name := path.Split(path.Clean(h.Name))
		if (name != binaries[0] && name != binaries[1]) || strings.Count(dir, "/") != 1 {
			continue
		}
		if _, dup := sums[name]; dup {
			return nil, fmt.Errorf("压缩包重复包含 %s", name)
		}
		if h.Size > maxBinary {
			return nil, fmt.Errorf("%s 过大", name)
		}
		sum := sha256.New()
		if err := writeSynced(filepath.Join(dst, name), io.TeeReader(tr, sum), 0o700); err != nil {
			return nil, err
		}
		sums[name] = hex.EncodeToString(sum.Sum(nil))
	}
	for _, name := range binaries {
		if sums[name] == "" {
			return nil, fmt.Errorf("压缩包缺少 %s", name)
		}
	}
	return sums, nil
}

func writeSynced(p string, r io.Reader, mode os.FileMode) error {
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	return errors.Join(err, f.Sync(), f.Close())
}

func fileSum(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func syncDir(p string) error {
	d, err := os.Open(p)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func fail(code protocol.ErrorCode, msg string) *protocol.Error {
	return &protocol.Error{Code: code, Message: msg}
}
