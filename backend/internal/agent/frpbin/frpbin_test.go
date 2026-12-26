package frpbin

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/version"
)

type entry struct {
	name string
	kind byte
	body string
}

func archive(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.kind, Mode: 0o755, Size: int64(len(e.body))}
		if e.kind == tar.TypeSymlink {
			h.Linkname, h.Size = "/etc/passwd", 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if e.kind == tar.TypeReg {
			tw.Write([]byte(e.body))
		}
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

// serve 提供 data，返回对应的资源与请求次数。
func serve(t *testing.T, data []byte) (protocol.Asset, *int) {
	t.Helper()
	hits := new(int)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { *hits++; w.Write(data) }))
	t.Cleanup(srv.Close)
	sum := sha256.Sum256(data)
	return protocol.Asset{Version: "1.2.3", FileName: "frp.tar.gz", URL: srv.URL, SHA256: hex.EncodeToString(sum[:])}, hits
}

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := New(filepath.Join(t.TempDir(), "versions"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

var good = []entry{{"frp_1/", tar.TypeDir, ""}, {"frp_1/frps", tar.TypeReg, "S"}, {"frp_1/frpc", tar.TypeReg, "C"}, {"frp_1/LICENSE", tar.TypeReg, "L"}}

func wantCode(t *testing.T, err *protocol.Error, code protocol.ErrorCode) {
	t.Helper()
	if err == nil || err.Code != code {
		t.Fatalf("期望 %s，实际 %v", code, err)
	}
}

func assertEmpty(t *testing.T, s *Store) {
	t.Helper()
	left, err := os.ReadDir(s.dir)
	if err != nil || len(left) != 0 {
		t.Fatalf("失败后不应留下文件：%v %v", left, err)
	}
}

func TestEnsureInstallsOnceAndRepairsDamage(t *testing.T) {
	a, hits := serve(t, archive(t, good...))
	s := newStore(t)
	for range 2 {
		if err := s.Ensure(t.Context(), a, nil); err != nil {
			t.Fatal(err)
		}
	}
	if *hits != 1 {
		t.Fatalf("应只下载一次，实际 %d", *hits)
	}
	damage(t, s, a)
	if err := s.Ensure(t.Context(), a, nil); err != nil {
		t.Fatal(err)
	}
	if got := content(s, a); *hits != 2 || got != "S" {
		t.Fatalf("程序损坏后应重新安装：下载 %d 次，内容 %q", *hits, got)
	}
}

func damage(t *testing.T, s *Store, a protocol.Asset) {
	t.Helper()
	if err := os.WriteFile(s.Path(a.Version, a.SHA256, protocol.KindFRPS), []byte("旧的"), 0o700); err != nil {
		t.Fatal(err)
	}
}

func content(s *Store, a protocol.Asset) string {
	got, _ := os.ReadFile(s.Path(a.Version, a.SHA256, protocol.KindFRPS))
	return string(got)
}

func TestInterruptedPublishKeepsOldRelease(t *testing.T) {
	a, _ := serve(t, archive(t, good...))
	s := newStore(t)
	if err := s.Ensure(t.Context(), a, nil); err != nil {
		t.Fatal(err)
	}
	damage(t, s, a) // 用不同内容区分新旧两份

	// 旧目录已移开，新目录改名失败：立即放回。
	s.rename = func(from, to string) error {
		if strings.Contains(from, tmpPrefix) {
			return errors.New("注入的错误")
		}
		return os.Rename(from, to)
	}
	wantCode(t, s.Ensure(t.Context(), a, nil), protocol.ErrInternal)
	if got := content(s, a); got != "旧的" {
		t.Fatalf("改名失败后旧程序丢失：%q", got)
	}

	// 同一位置退出：重新打开时放回。
	s.rename = func(from, to string) error {
		if strings.Contains(from, tmpPrefix) {
			panic("模拟退出")
		}
		return os.Rename(from, to)
	}
	func() {
		defer func() { recover() }()
		s.Ensure(t.Context(), a, nil)
	}()
	if got := content(s, a); got != "" {
		t.Fatalf("没有停在两次改名之间：%q", got)
	}
	s, err := New(s.dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := content(s, a); got != "旧的" {
		t.Fatalf("重启后旧程序没有恢复：%q", got)
	}
	if err := s.Ensure(t.Context(), a, nil); err != nil || content(s, a) != "S" {
		t.Fatalf("之后应能重新安装：%v", err)
	}
	if left, _ := os.ReadDir(s.dir); len(left) != 1 {
		t.Fatalf("留下了多余的目录：%v", left)
	}
}

// 新目录改名失败，旧目录也没能放回：再次安装仍失败时，不能丢掉仅存的旧程序。
func TestRepeatedPublishFailureKeepsOldRelease(t *testing.T) {
	a, _ := serve(t, archive(t, good...))
	s := newStore(t)
	if err := s.Ensure(t.Context(), a, nil); err != nil {
		t.Fatal(err)
	}
	damage(t, s, a)
	dst := s.release(a.Version, a.SHA256)
	s.rename = func(from, to string) error {
		if to == dst {
			return errors.New("注入的错误")
		}
		return os.Rename(from, to)
	}
	for range 3 {
		wantCode(t, s.Ensure(t.Context(), a, nil), protocol.ErrInternal)
	}
	again, err := New(s.dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := content(again, a); got != "旧的" {
		t.Fatalf("仅存的旧程序丢失：%q", got)
	}
	s.rename = os.Rename
	if err := s.Ensure(t.Context(), a, nil); err != nil || content(s, a) != "S" {
		t.Fatalf("之后应能重新安装：%v", err)
	}
	if left, _ := os.ReadDir(s.dir); len(left) != 1 {
		t.Fatalf("留下了多余的目录：%v", left)
	}
}

// 同一版本号的不同安装包各自存放，先校验过的程序不会被换掉。
func TestSameVersionDifferentArchive(t *testing.T) {
	a, _ := serve(t, archive(t, good...))
	other := append([]entry{}, good...)
	other[1].body = "另一份"
	b, _ := serve(t, archive(t, other...))
	s := newStore(t)
	for _, asset := range []protocol.Asset{a, b} {
		if err := s.Ensure(t.Context(), asset, nil); err != nil {
			t.Fatal(err)
		}
	}
	if content(s, a) != "S" || content(s, b) != "另一份" {
		t.Fatalf("两份程序互相影响：%q %q", content(s, a), content(s, b))
	}
}

func TestExtractLimits(t *testing.T) {
	padded := append([]entry{{"frp_1/doc", tar.TypeReg, strings.Repeat("x", 64<<10)}}, good...)
	a, _ := serve(t, archive(t, padded...))
	for name, limit := range map[string]func(*Store){
		"总大小": func(s *Store) { s.expanded = 32 << 10 },
		"条目数": func(s *Store) { s.entries = len(padded) - 1 },
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			limit(s)
			wantCode(t, s.Ensure(t.Context(), a, nil), protocol.ErrDownloadFailed)
			assertEmpty(t, s)
		})
	}
	s := newStore(t)
	s.entries = len(padded) // 恰好等于上限时允许
	if err := s.Ensure(t.Context(), a, nil); err != nil {
		t.Fatal(err)
	}
	// 解压期间取消。
	file := filepath.Join(t.TempDir(), "a")
	if err := os.WriteFile(file, archive(t, padded...), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.extract(ctx, file, filepath.Join(t.TempDir(), "out")); !errors.Is(err, context.Canceled) {
		t.Fatalf("取消后仍在解压：%v", err)
	}
}

func TestDownloadErrorHidesURL(t *testing.T) {
	gone := httptest.NewServer(nil)
	gone.Close()
	host := strings.TrimPrefix(gone.URL, "http://")
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, gone.URL+"/signed?X-Signature=hush-signature", http.StatusFound)
	}))
	defer redirect.Close()
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://%zz/hush-signature")
		w.WriteHeader(http.StatusFound)
	}))
	defer broken.Close()
	for name, u := range map[string]string{
		"直接":  "http://hush-user:hush-password@" + host + "/f?token=hush-token",
		"重定向": redirect.URL, "无效的重定向": broken.URL,
	} {
		a, _ := serve(t, archive(t, good...))
		a.URL = u
		err := newStore(t).Ensure(t.Context(), a, nil)
		wantCode(t, err, protocol.ErrDownloadFailed)
		if strings.Contains(err.Message, "hush") || !strings.Contains(err.Message, "127.0.0.1") {
			t.Errorf("%s：%s", name, err.Message)
		}
	}
}

func TestEnsureRejectsChecksumMismatch(t *testing.T) {
	a, _ := serve(t, archive(t, good...))
	a.SHA256 = hex.EncodeToString(make([]byte, 32))
	s := newStore(t)
	wantCode(t, s.Ensure(t.Context(), a, nil), protocol.ErrChecksumMismatch)
	assertEmpty(t, s)
}

func TestMismatchKeepsInstalledVersion(t *testing.T) {
	a, _ := serve(t, archive(t, good...))
	s := newStore(t)
	if err := s.Ensure(t.Context(), a, nil); err != nil {
		t.Fatal(err)
	}
	bad := a
	bad.SHA256 = hex.EncodeToString(make([]byte, 32))
	wantCode(t, s.Ensure(t.Context(), bad, nil), protocol.ErrChecksumMismatch)
	if !s.installed(a) {
		t.Fatal("校验失败破坏了已安装的版本")
	}
}

func TestEnsureRejectsUnsafeInput(t *testing.T) {
	for name, extra := range map[string]entry{
		"越界路径": {"../evil", tar.TypeReg, "x"},
		"绝对路径": {"/evil", tar.TypeReg, "x"},
		"符号链接": {"frp_1/link", tar.TypeSymlink, ""},
		"重复程序": {"frp_2/frps", tar.TypeReg, "x"},
	} {
		t.Run(name, func(t *testing.T) {
			a, _ := serve(t, archive(t, append(append([]entry{}, good...), extra)...))
			s := newStore(t)
			wantCode(t, s.Ensure(t.Context(), a, nil), protocol.ErrDownloadFailed)
			assertEmpty(t, s)
		})
	}
	a, hits := serve(t, archive(t, good...))
	s := newStore(t)
	for _, change := range []func(*protocol.Asset){
		func(a *protocol.Asset) { a.Version = "../1.2.3" },
		func(a *protocol.Asset) { a.SHA256 = "" },
	} {
		b := a
		change(&b)
		wantCode(t, s.Ensure(t.Context(), b, nil), protocol.ErrInvalid)
	}
	if *hits != 0 {
		t.Fatal("参数无效时不应下载")
	}
	b := a
	b.URL = "file:///etc/passwd"
	wantCode(t, s.Ensure(t.Context(), b, nil), protocol.ErrDownloadFailed)
}

func TestBaseline(t *testing.T) {
	a, ok := Baseline(version.BaselineFRP, "linux", "amd64")
	if !ok || a.URL != "https://github.com/fatedier/frp/releases/download/v0.72.1/frp_0.72.1_linux_amd64.tar.gz" {
		t.Fatalf("基准版本与 version.BaselineFRP 不一致：%+v", a)
	}
	if _, ok := Baseline("9.9.9", "linux", "amd64"); ok {
		t.Fatal("未知版本不应返回校验值")
	}
}
