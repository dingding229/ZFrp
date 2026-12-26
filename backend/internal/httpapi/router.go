// Package httpapi 提供路由、鉴权入口、统一错误与响应格式。业务处理函数在各模块内。
package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
)

const Prefix = "/api/v1"

const defaultMaxBody = 1 << 20 // 1 MiB

// Access 声明接口的鉴权方式。每条路由都必须显式声明。
type Access int

const (
	Public Access = iota + 1 // 无需登录
	Admin                    // 管理员会话
	Agent                    // 节点凭证
)

// HandlerFunc 返回的错误会统一转换为错误响应；返回错误前不得写入响应体。
type HandlerFunc func(w http.ResponseWriter, r *http.Request) error

// Router 供各模块注册自己的路由。pattern 形如 "GET /nodes/{id}"，不含 /api/v1 前缀。
type Router interface {
	Handle(pattern string, access Access, h HandlerFunc, opts ...Option)
}

// Module 是能注册路由的业务模块。
type Module interface{ Routes(r Router) }

type route struct{ maxBody int64 }

// Option 调整单条路由的行为。
type Option func(*route)

// WithMaxBody 修改请求体上限，默认 1 MiB。
func WithMaxBody(n int64) Option { return func(r *route) { r.maxBody = n } }

// Principal 是通过鉴权的调用者。
type Principal struct {
	SessionID    string // Admin
	NodeID       string // Agent
	CredentialID string // Agent
}

// AdminAuthenticator 由 auth 模块实现。
type AdminAuthenticator interface {
	AuthenticateAdmin(r *http.Request) (Principal, error)
}

// AgentAuthenticator 由 node 模块实现。
type AgentAuthenticator interface {
	AuthenticateAgent(r *http.Request) (Principal, error)
}

// Options 是构造 HTTP 处理器所需的依赖。
type Options struct {
	Log            *slog.Logger
	AdminAuth      AdminAuthenticator
	AgentAuth      AgentAuthenticator
	TrustedProxies []netip.Prefix
	PublicURL      *url.URL // 可为 nil
	WebDir         string
	Ready          func(ctx context.Context) error
	Modules        []Module
}

type server struct {
	Options
	mux            *http.ServeMux
	proxyWarningAt atomic.Int64
}

// New 组装完整的 HTTP 处理器。
func New(o Options) (http.Handler, error) {
	if o.Log == nil || o.AdminAuth == nil || o.AgentAuth == nil || o.Ready == nil {
		return nil, errors.New("httpapi: 缺少必要依赖")
	}
	s := &server{Options: o, mux: http.NewServeMux()}
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_ = WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	s.mux.HandleFunc("GET /readyz", s.ready)
	for _, m := range o.Modules {
		m.Routes(s)
	}
	s.mux.Handle("/api/", s.adapt(func(http.ResponseWriter, *http.Request) error { return apierr.NotFound("接口") }))
	if o.WebDir != "" {
		web, err := newStatic(o.WebDir)
		if err != nil {
			return nil, err
		}
		s.mux.Handle("/", web)
	}
	return s.middleware(s.mux), nil
}

func (s *server) Handle(pattern string, access Access, h HandlerFunc, opts ...Option) {
	method, path, ok := strings.Cut(pattern, " ")
	if !ok || !strings.HasPrefix(path, "/") {
		panic("httpapi: 路由格式无效: " + pattern)
	}
	rt := route{maxBody: defaultMaxBody}
	for _, opt := range opts {
		opt(&rt)
	}
	guarded := func(w http.ResponseWriter, r *http.Request) error {
		r.Body = http.MaxBytesReader(w, r.Body, rt.maxBody)
		var p Principal
		var err error
		switch access {
		case Public:
		case Admin:
			p, err = s.AdminAuth.AuthenticateAdmin(r)
		case Agent:
			p, err = s.AgentAuth.AuthenticateAgent(r)
		default:
			err = errors.New("路由未声明鉴权方式: " + pattern)
		}
		if err != nil {
			return err
		}
		return h(w, r.WithContext(context.WithValue(r.Context(), principalKey, p)))
	}
	s.mux.Handle(method+" "+Prefix+path, s.adapt(guarded))
}

func (s *server) adapt(h HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := h(w, r); err != nil {
			s.writeError(w, r, err)
		}
	})
}

func (s *server) ready(w http.ResponseWriter, r *http.Request) {
	if err := s.Ready(r.Context()); err != nil {
		s.writeError(w, r, apierr.New(http.StatusServiceUnavailable, "not_ready", "服务尚未就绪").WithCause(err))
		return
	}
	_ = WriteJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

// Todo 返回 501 的占位处理函数。实现后替换为真正的处理函数。
func Todo(feature string) HandlerFunc {
	return func(http.ResponseWriter, *http.Request) error { return apierr.NotImplemented(feature) }
}
