package frpbin

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	if err := os.WriteFile(s.Path("1.2.3", protocol.KindFRPS), []byte("被改动"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.Ensure(t.Context(), a, nil); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(s.Path("1.2.3", protocol.KindFRPS))
	if *hits != 2 || string(got) != "S" {
		t.Fatalf("程序损坏后应重新安装：下载 %d 次，内容 %q", *hits, got)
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
