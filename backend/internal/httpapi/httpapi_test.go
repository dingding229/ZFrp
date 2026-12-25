package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
)

type deny struct{}

func (deny) AuthenticateAdmin(*http.Request) (Principal, error) {
	return Principal{}, apierr.Unauthorized()
}
func (deny) AuthenticateAgent(*http.Request) (Principal, error) {
	return Principal{NodeID: "nod_1"}, nil
}

type routes func(Router)

func (f routes) Routes(r Router) { f(r) }

func newTestServer(t *testing.T, f routes, public ...string) http.Handler {
	t.Helper()
	var publicURL *url.URL
	if len(public) > 0 {
		publicURL, _ = url.Parse(public[0])
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>home"), 0o600); err != nil {
		t.Fatal(err)
	}
	h, err := New(Options{Log: slog.New(slog.DiscardHandler), AdminAuth: deny{}, AgentAuth: deny{},
		Ready: func(context.Context) error { return errors.New("db down") }, WebDir: dir, PublicURL: publicURL, Modules: []Module{f}})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestRouting(t *testing.T) {
	h := newTestServer(t, func(r Router) {
		r.Handle("GET /secret", Admin, func(http.ResponseWriter, *http.Request) error { panic("不应执行") })
		r.Handle("GET /todo", Public, Todo("x"))
		r.Handle("GET /boom", Public, func(http.ResponseWriter, *http.Request) error { panic("密码 hunter2") })
		r.Handle("GET /fail", Public, func(http.ResponseWriter, *http.Request) error { return errors.New("内部细节") })
		r.Handle("GET /agent", Agent, func(w http.ResponseWriter, r *http.Request) error {
			return WriteJSON(w, 200, PrincipalFrom(r.Context()).NodeID)
		})
		r.Handle("POST /body", Public, func(w http.ResponseWriter, r *http.Request) error {
			var v struct{ A int }
			return ReadJSON(r, &v)
		}, WithMaxBody(16))
	})
	for _, tc := range []struct {
		method, path, body string
		status             int
		contains           string
	}{
		{"GET", "/healthz", "", 200, "ok"},
		{"GET", "/readyz", "", 503, "not_ready"},
		{"GET", "/api/v1/secret", "", 401, "unauthorized"},
		{"GET", "/api/v1/todo", "", 501, "not_implemented"},
		{"GET", "/api/v1/boom", "", 500, "internal_error"},
		{"GET", "/api/v1/fail", "", 500, "internal_error"},
		{"GET", "/api/v1/agent", "", 200, "nod_1"},
		{"GET", "/api/v1/none", "", 404, "not_found"},
		{"POST", "/api/v1/body", `{"a":1}`, 200, ""},
		{"POST", "/api/v1/body", `{"b":1}`, 400, "bad_request"},
		{"POST", "/api/v1/body", `{"a":1111111111111111111}`, 413, "payload_too_large"},
		{"GET", "/", "", 200, "home"},
		{"GET", "/tunnels/abc", "", 200, "home"},
		{"GET", "/assets/none.js", "", 404, ""},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
		body, _ := io.ReadAll(w.Body)
		if w.Code != tc.status || !strings.Contains(string(body), tc.contains) {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, w.Code, body)
		}
		if strings.Contains(string(body), "hunter2") || strings.Contains(string(body), "内部细节") {
			t.Errorf("响应泄露内部信息: %s", body)
		}
		if w.Code >= 400 && strings.HasPrefix(tc.path, "/api/") {
			var e errorBody
			if json.Unmarshal(body, &e) != nil || e.Error.RequestID == "" || e.Error.RequestID != w.Header().Get("X-Request-Id") {
				t.Errorf("错误格式不符: %s", body)
			}
		}
	}
}

func TestCrossOriginDenied(t *testing.T) {
	h := newTestServer(t, func(r Router) { r.Handle("POST /x", Public, Todo("x")) })
	r := httptest.NewRequest("POST", "/api/v1/x", nil)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "cross_origin_denied") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestOriginCheck(t *testing.T) {
	const public = "https://panel.example.com"
	for _, tc := range []struct {
		name, public, method, host, origin, site string
		allowed                                  bool
	}{
		{"代理改写 Host，无 Sec-Fetch-Site", public, "POST", "panel:8080", public, "", true},
		{"正常浏览器请求", public, "POST", "panel.example.com", public, "same-origin", true},
		{"非浏览器客户端", public, "POST", "panel:8080", "", "", true},
		{"跨站读取不拦截", public, "GET", "panel:8080", "https://evil.example", "cross-site", true},
		{"其他站点", public, "POST", "panel.example.com", "https://evil.example", "", false},
		{"Origin 与伪造的 Host 相同", public, "POST", "evil.example", "https://evil.example", "", false},
		{"Origin 不符但声称同源", public, "POST", "panel.example.com", "https://evil.example", "same-origin", false},
		{"协议不同", public, "POST", "panel.example.com", "http://panel.example.com", "", false},
		{"端口不同", public, "POST", "panel.example.com", public + ":8443", "", false},
		{"子域名", public, "POST", "panel.example.com", "https://x.panel.example.com", "same-site", false},
		{"不透明来源", public, "POST", "panel.example.com", "null", "", false},
		{"无 Origin 的跨站请求", public, "POST", "panel.example.com", "", "cross-site", false},
		{"直接连接，同源", "", "POST", "127.0.0.1:8080", "http://127.0.0.1:8080", "", true},
		{"直接连接，跨站", "", "POST", "127.0.0.1:8080", "http://evil.example", "", false},
	} {
		var args []string
		if tc.public != "" {
			args = []string{tc.public}
		}
		h := newTestServer(t, func(r Router) {
			r.Handle("GET /x", Public, Todo("x"))
			r.Handle("POST /x", Public, Todo("x"))
		}, args...)
		r := httptest.NewRequest(tc.method, "/api/v1/x", nil)
		r.Host = tc.host
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		if tc.site != "" {
			r.Header.Set("Sec-Fetch-Site", tc.site)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if allowed := w.Code == http.StatusNotImplemented; allowed != tc.allowed {
			t.Errorf("%s: 状态码 %d", tc.name, w.Code)
		}
	}
}

func TestClientIP(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	for _, tc := range []struct{ peer, xff, want string }{
		{"1.2.3.4:5", "9.9.9.9", "1.2.3.4"}, // 不可信来源伪造的头被忽略
		{"10.0.0.1:5", "9.9.9.9, 8.8.8.8", "8.8.8.8"},
		{"10.0.0.1:5", "8.8.8.8, 10.0.0.2", "8.8.8.8"},
		{"10.0.0.1:5", "", "10.0.0.1"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = tc.peer
		r.Header.Set("X-Forwarded-For", tc.xff)
		if got := clientIP(r, trusted); got != tc.want {
			t.Errorf("%+v: got %s", tc, got)
		}
	}
}

func TestParsePage(t *testing.T) {
	if p, err := ParsePage(httptest.NewRequest("GET", "/?page=3&page_size=50", nil)); err != nil || p.Offset() != 100 {
		t.Fatalf("%+v %v", p, err)
	}
	if _, err := ParsePage(httptest.NewRequest("GET", "/?page_size=101", nil)); err == nil {
		t.Fatal("应拒绝过大的分页")
	}
}

func TestProxyMismatchLogsOnlyPeerAndIsGloballyRateLimited(t *testing.T) {
	var out strings.Builder
	h, err := New(Options{Log: slog.New(slog.NewTextHandler(&out, nil)), AdminAuth: deny{}, AgentAuth: deny{}, Ready: func(context.Context) error { return nil },
		PublicURL: &url.URL{Scheme: "https", Host: "panel.example"}, TrustedProxies: []netip.Prefix{netip.MustParsePrefix("192.0.2.10/32")}})
	if err != nil {
		t.Fatal(err)
	}
	request := func(peer, xff string) {
		r := httptest.NewRequest("GET", "/healthz", nil)
		r.RemoteAddr = peer
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		h.ServeHTTP(httptest.NewRecorder(), r)
	}
	request("192.0.2.10:1234", "203.0.113.1")
	request("192.0.2.11:1234", "")
	if out.Len() != 0 {
		t.Fatalf("trusted or unforwarded requests warned: %s", out.String())
	}
	request("192.0.2.11:1234", "forged-header-content")
	request("192.0.2.12:1234", "other-forged-header-content")
	got := out.String()
	if strings.Count(got, "ZFRP_TRUSTED_PROXIES") != 1 || !strings.Contains(got, "peer_ip=192.0.2.11") || strings.Contains(got, "forged-header-content") || strings.Contains(got, "192.0.2.12") {
		t.Fatal(got)
	}
}
