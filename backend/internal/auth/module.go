// Package auth 负责管理员登录、会话、两步验证与审计。数据表：admin、admin_recovery_codes、sessions、login_attempts、audit_logs。
package auth

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

// AuditEntry 是一条审计记录。IP 与请求 ID 从 context 取得。
type AuditEntry struct {
	Actor      string // admin、system、agent
	Action     string // 形如 tunnel.create
	TargetType string
	TargetID   string
	Failed     bool
	Detail     map[string]any // 写入前按字段名脱敏
}

// Auditor 供所有模块记录写操作。传入事务可让审计与业务改动一起提交。
type Auditor interface {
	Record(ctx context.Context, q store.Querier, e AuditEntry) error
}

type Deps struct {
	Log        *slog.Logger
	DB         *store.DB
	Secrets    *secret.Box
	Bus        *events.Bus
	SetupToken string
	PublicURL  *url.URL // 为 nil 时按直接连接判断；规则见 docs/architecture.md 的“对外地址”
}

type Module struct{ Deps }

var (
	_ httpapi.AdminAuthenticator = (*Module)(nil)
	_ Auditor                    = (*Module)(nil)
)

func New(d Deps) *Module { return &Module{d} }

// AuthenticateAdmin 未实现前一律拒绝，因此所有需要登录的接口都不会放行。
func (m *Module) AuthenticateAdmin(*http.Request) (httpapi.Principal, error) {
	return httpapi.Principal{}, apierr.NotImplemented("auth.session")
}

func (m *Module) Record(context.Context, store.Querier, AuditEntry) error {
	return apierr.NotImplemented("auth.audit")
}

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /auth/setup", httpapi.Public, httpapi.Todo("auth.setup_status"))
	r.Handle("POST /auth/setup", httpapi.Public, httpapi.Todo("auth.setup"))
	r.Handle("POST /auth/login", httpapi.Public, httpapi.Todo("auth.login"))
	r.Handle("POST /auth/logout", httpapi.Admin, httpapi.Todo("auth.logout"))
	r.Handle("GET /auth/me", httpapi.Admin, httpapi.Todo("auth.me"))
	r.Handle("POST /auth/password", httpapi.Admin, httpapi.Todo("auth.change_password"))
	r.Handle("GET /auth/sessions", httpapi.Admin, httpapi.Todo("auth.list_sessions"))
	r.Handle("DELETE /auth/sessions", httpapi.Admin, httpapi.Todo("auth.revoke_other_sessions"))
	r.Handle("DELETE /auth/sessions/{id}", httpapi.Admin, httpapi.Todo("auth.revoke_session"))
	r.Handle("POST /auth/totp/setup", httpapi.Admin, httpapi.Todo("auth.totp_setup"))
	r.Handle("POST /auth/totp/enable", httpapi.Admin, httpapi.Todo("auth.totp_enable"))
	r.Handle("POST /auth/totp/disable", httpapi.Admin, httpapi.Todo("auth.totp_disable"))
	r.Handle("GET /audit-logs", httpapi.Admin, httpapi.Todo("auth.list_audit_logs"))
}
