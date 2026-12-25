package httpapi

import (
	"context"
	"net/http"
	"net/netip"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/id"
)

type ctxKey int

const (
	requestIDKey ctxKey = iota
	clientIPKey
	principalKey
)

func RequestID(ctx context.Context) string { v, _ := ctx.Value(requestIDKey).(string); return v }

// ClientIP 返回真实客户端地址，已处理可信反向代理。
func ClientIP(ctx context.Context) string { v, _ := ctx.Value(clientIPKey).(string); return v }

func PrincipalFrom(ctx context.Context) Principal {
	v, _ := ctx.Value(principalKey).(Principal)
	return v
}

type recorder struct {
	http.ResponseWriter
	status int
}

func (r *recorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

// Unwrap 让 http.ResponseController 与 WebSocket 升级能拿到底层连接。
func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (s *server) middleware(next http.Handler) http.Handler {
	csrf := http.NewCrossOriginProtection()
	protected := s.adapt(func(w http.ResponseWriter, r *http.Request) error {
		if !s.originAllowed(csrf, r) {
			return apierr.New(http.StatusForbidden, "cross_origin_denied", "拒绝跨站请求")
		}
		next.ServeHTTP(w, r)
		return nil
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		reqID := id.New("req")
		s.warnUntrustedProxy(r, start)
		ip := clientIP(r, s.TrustedProxies)
		ctx := context.WithValue(r.Context(), requestIDKey, reqID)
		r = r.WithContext(context.WithValue(ctx, clientIPKey, ip))
		rec := &recorder{ResponseWriter: w}

		h := w.Header()
		h.Set("X-Request-Id", reqID)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		// Naive UI 在运行时注入样式，因此 style-src 需要 unsafe-inline。
		h.Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'self'; frame-ancestors 'none'")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			h.Set("Cache-Control", "no-store")
		}

		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				s.Log.Error("处理请求时发生 panic", "request_id", reqID, "panic", v, "stack", string(debug.Stack()))
				if rec.status == 0 {
					s.writeError(rec, r, apierr.New(http.StatusInternalServerError, "internal_error", "服务器内部错误"))
				}
			}
			// 只记录路径，不记录查询参数，避免泄露其中的敏感值。
			s.Log.Debug("http", "request_id", reqID, "method", r.Method, "path", r.URL.Path,
				"status", rec.status, "ip", ip, "duration_ms", time.Since(start).Milliseconds())
		}()
		protected.ServeHTTP(rec, r)
	})
}

// originAllowed 拒绝浏览器的跨站写请求；agent 与命令行不带 Origin 和 Sec-Fetch-Site，不受影响。
//
// 设置了对外地址时只信任与它完全相同的 Origin，不参考 Host：代理可能改写 Host，
// 客户端也可以伪造。未设置时按直接连接处理，由标准库比较 Origin 与 Host。
func (s *server) originAllowed(direct *http.CrossOriginProtection, r *http.Request) bool {
	if s.PublicURL == nil {
		return direct.Check(r) == nil
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		return origin == s.PublicURL.String()
	}
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "none", "same-origin":
		return true
	}
	return false
}

// 只记录经过解析的 TCP 对端，永远不记录 X-Forwarded-For 的内容。
// 所有对端共用频率上限，外部请求伪造该头也无法刷屏。
func (s *server) warnUntrustedProxy(r *http.Request, now time.Time) {
	if s.PublicURL == nil || r.Header.Get("X-Forwarded-For") == "" {
		return
	}
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return
	}
	addr := peer.Addr().Unmap()
	if trustedPeer(addr, s.TrustedProxies) {
		return
	}
	last, stamp := s.proxyWarningAt.Load(), now.UnixMilli()
	if last != 0 && stamp-last < (10*time.Minute).Milliseconds() {
		return
	}
	if s.proxyWarningAt.CompareAndSwap(last, stamp) {
		s.Log.WarnContext(r.Context(), "忽略了来自不可信直接来源的 X-Forwarded-For，请核对 ZFRP_TRUSTED_PROXIES（Compose 中可能是网桥网关）", "peer_ip", addr.String())
	}
}

func trustedPeer(addr netip.Addr, trusted []netip.Prefix) bool {
	return slices.ContainsFunc(trusted, func(p netip.Prefix) bool { return p.Contains(addr) })
}

// clientIP 仅当直接来源是可信代理时才采用 X-Forwarded-For，并从右向左取第一个不可信地址。
func clientIP(r *http.Request, trusted []netip.Prefix) string {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	cur := peer.Addr().Unmap()
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for _, hop := range slices.Backward(hops) {
		if !trustedPeer(cur, trusted) {
			break
		}
		a, err := netip.ParseAddr(strings.TrimSpace(hop))
		if err != nil {
			break
		}
		cur = a.Unmap()
	}
	return cur.String()
}
