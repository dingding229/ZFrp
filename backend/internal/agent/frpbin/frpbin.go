// Package frpbin 下载、校验并存放各版本的官方 frp 程序。
package frpbin

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

const (
	maxArchive      = 200 << 20
	maxBinary       = 200 << 20
	maxExpanded     = 500 << 20 // 解压后的总大小，含不需要的文件
	maxEntries      = 1000
	downloadTimeout = 15 * time.Minute
	manifestName    = "manifest.json"
	tmpPrefix       = ".tmp-"
	oldSuffix       = ".old"
)

var (
	versionPattern = regexp.MustCompile(`^\d+\.\d+\.\d+(-[0-9A-Za-z][0-9A-Za-z.]*)?$`)
	binaries       = []string{string(protocol.KindFRPS), string(protocol.KindFRPC)}
)

// ValidVersion 判断版本号格式，不带 v 前缀。版本号会用作目录名，因此必须先检查。
func ValidVersion(v string) bool { return len(v) <= 64 && versionPattern.MatchString(v) }

// Store 管理 <状态目录>/versions。每个安装包解压到以“版本-SHA256”命名的目录，发布后不再改动，
// 因此校验、启动与恢复用的始终是同一份程序。
type Store struct {
	dir    string
	client *http.Client
	slot   chan struct{} // 同一时间只下载一个文件

	// 以下在测试中替换。
	rename   func(from, to string) error
	expanded int64
	entries  int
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
	if err := recoverPublish(dir); err != nil {
		return nil, err
	}
	if client == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.ResponseHeaderTimeout = 30 * time.Second
		client = &http.Client{Transport: t}
	}
	return &Store{dir: dir, client: client, slot: make(chan struct{}, 1),
		rename: os.Rename, expanded: maxExpanded, entries: maxEntries}, nil
}

// recoverPublish 清理中断的安装。替换到一半时旧目录还在，把它放回原处。
func recoverPublish(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if name, ok := strings.CutSuffix(p, oldSuffix); ok {
			if _, err := os.Lstat(name); errors.Is(err, os.ErrNotExist) {
				if err := os.Rename(p, name); err != nil {
					return err
				}
				continue
			} else if err != nil {
				return err
			}
		} else if !strings.HasPrefix(e.Name(), tmpPrefix) {
			continue
		}
		if err := os.RemoveAll(p); err != nil {
			return err
		}
	}
	return syncDir(dir)
}

// Path 返回某个安装包中程序的路径，不检查是否存在。sha256 是安装包的校验值。
func (s *Store) Path(version, sha256 string, kind protocol.Kind) string {
	return filepath.Join(s.release(version, sha256), string(kind))
}

func (s *Store) release(version, sha256 string) string {
	return filepath.Join(s.dir, version+"-"+strings.ToLower(sha256))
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
	dir := s.release(a.Version, a.SHA256)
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
	files, err := s.extract(ctx, archive, out)
	if err != nil {
		return fail(protocol.ErrDownloadFailed, "解压 frp 失败: "+err.Error())
	}
	raw, err := json.Marshal(manifest{ArchiveSHA256: strings.ToLower(a.SHA256), Files: files})
	if err == nil {
		err = writeSynced(filepath.Join(out, manifestName), strings.NewReader(string(raw)), 0o600)
	}
	if err == nil {
		err = s.publish(out, s.release(a.Version, a.SHA256))
	}
	if err != nil {
		return fail(protocol.ErrInternal, "保存 frp 程序: "+err.Error())
	}
	return nil
}

// publish 把 src 发布为 dst。dst 只在内容损坏需要重装时才存在：先移到一旁，新目录落盘后再删除；
// 中途失败则放回，中途退出则由 New 放回。正在运行的旧程序不受影响。
func (s *Store) publish(src, dst string) error {
	if err := syncDir(src); err != nil {
		return err
	}
	old := dst + oldSuffix
	replacing := true
	if _, err := os.Lstat(dst); err == nil {
		if err := os.RemoveAll(old); err != nil {
			return err
		}
		if err := s.rename(dst, old); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	} else if _, err := os.Lstat(old); errors.Is(err, os.ErrNotExist) {
		replacing = false
	} else if err != nil {
		return err
	} // 否则上次替换失败后没能放回，old 是仅存的一份，发布成功前不能删除
	if err := s.rename(src, dst); err != nil {
		if replacing {
			err = errors.Join(err, s.rename(old, dst))
		}
		return err
	}
	if err := syncDir(s.dir); err != nil {
		return err // 旧目录保留到下次安装或启动
	}
	return os.RemoveAll(old)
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
		return "", errors.New("下载地址无效")
	}
	req.Header.Set("User-Agent", "zfrp-agent")
	resp, err := s.client.Do(req)
	if err != nil {
		return "", describe(u, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s 返回状态 %d", resp.Request.URL.Hostname(), resp.StatusCode)
	}
	h := sha256.New()
	limited := &io.LimitedReader{R: resp.Body, N: maxArchive + 1}
	if err := writeSynced(dst, io.TeeReader(limited, h), 0o600); err != nil {
		return "", describe(resp.Request.URL, err)
	}
	if limited.N <= 0 {
		return "", errors.New("文件过大")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// describe 只说明主机与错误类别。下载地址（包括重定向后的）可能带有用户信息或签名，不能原样写入结果。
func describe(u *url.URL, err error) error {
	host := u.Hostname()
	if e, ok := errors.AsType[*url.Error](err); ok {
		if target, perr := url.Parse(e.URL); perr == nil && target.Host != "" {
			host = target.Hostname()
		}
	}
	reason := "请求失败"
	_, dns := errors.AsType[*net.DNSError](err)
	_, cert := errors.AsType[*tls.CertificateVerificationError](err)
	errno, sys := errors.AsType[syscall.Errno](err)
	timeout, isNet := errors.AsType[net.Error](err)
	switch {
	case errors.Is(err, context.Canceled):
		reason = "已取消"
	case dns:
		reason = "无法解析域名"
	case cert:
		reason = "证书校验未通过"
	case errors.Is(err, context.DeadlineExceeded) || isNet && timeout.Timeout():
		reason = "超时"
	case sys:
		reason = errno.Error()
	case errors.Is(err, io.ErrUnexpectedEOF):
		reason = "连接中断"
	}
	return fmt.Errorf("%s：%s", host, reason)
}

// guard 限制读出的总字节数，并让长时间的解压可以取消。
type guard struct {
	ctx  context.Context
	r    io.Reader
	left int64
}

func (g *guard) Read(p []byte) (int, error) {
	if err := g.ctx.Err(); err != nil {
		return 0, err
	}
	if g.left <= 0 {
		return 0, errors.New("解压后的内容过大")
	}
	n, err := g.r.Read(p[:min(int64(len(p)), g.left)])
	g.left -= int64(n)
	return n, err
}

// extract 只取出 <目录>/frps 与 <目录>/frpc，遇到越界路径或链接时整体拒绝。
func (s *Store) extract(ctx context.Context, archive, dst string) (map[string]string, error) {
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
	tr := tar.NewReader(&guard{ctx: ctx, r: gz, left: s.expanded + 1})
	for n := 0; ; n++ {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if n >= s.entries {
			return nil, errors.New("压缩包条目过多")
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
