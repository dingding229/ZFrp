// Package backup 创建、下载、定时执行与恢复备份。数据表：backups、backup_schedule。
package backup

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/settings"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const (
	pendingDir   = "restore-pending"
	maxBackupLen = 1 << 30
)

// SensitiveOperationConfirmer verifies the current session, password, and (if
// enabled) its second factor using the auth module's unified policy.
type SensitiveOperationConfirmer interface {
	ConfirmSensitiveOperation(w http.ResponseWriter, r *http.Request, password, code, action, passwordField, codeField string) error
}

// RestoreHook repairs module-specific state in the private restore transaction.
// The querier is valid only during the call; hooks must not change live state or
// emit external effects because the transaction and restore can still fail.
type RestoreHook = func(ctx context.Context, q store.Querier) error

type Deps struct {
	Log                         *slog.Logger
	DB                          *store.DB
	Secrets                     *secret.Box
	Bus                         *events.Bus
	Audit                       auth.Auditor
	Settings                    settings.Service
	DataDir                     string
	KeyPath                     string
	Dir                         string
	Restart                     func() // 请求面板优雅重启，使待恢复的数据生效
	SensitiveOperationConfirmer SensitiveOperationConfirmer
	RestoreHooks                []RestoreHook
}

type Module struct {
	Deps
	upload          sync.Mutex
	uploadIdle      time.Duration
	publicationSync func(string) error
	gate            sync.Mutex // one expensive KDF/snapshot/restore operation at a time
	jobs            chan backupJob
	ready           atomic.Bool
	failure         atomic.Pointer[string]
	recheckInterval time.Duration
}

type backupJob struct {
	record     Backup
	passphrase []byte
}

func New(d Deps) *Module { return &Module{Deps: d, jobs: make(chan backupJob, 1)} }

func (m *Module) tryLock() bool { return m.ready.Load() && m.gate.TryLock() }
func busy() error               { return apierr.Conflict("backup_busy", "已有备份或恢复正在执行") }
func (m *Module) requireNoPending() error {
	_, err := os.Lstat(filepath.Join(m.DataDir, pendingDir))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return busy()
}

func (m *Module) available(next httpapi.HandlerFunc) httpapi.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		if !m.ready.Load() {
			reason := "awaiting_archive_registration"
			if saved := m.failure.Load(); saved != nil {
				reason = *saved
			}
			w.Header().Set("Retry-After", "60")
			return apierr.New(503, "backup_unavailable", "备份模块暂不可用："+reason)
		}
		return next(w, r)
	}
}

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /backups", httpapi.Admin, m.available(m.list))
	r.Handle("POST /backups", httpapi.Admin, m.available(m.create))
	r.Handle("DELETE /backups/{id}", httpapi.Admin, m.available(m.delete))
	r.Handle("GET /backups/{id}/download", httpapi.Admin, m.available(m.download))
	r.Handle("POST /backups/restore", httpapi.Admin, m.available(m.restore), httpapi.WithMaxBody(maxBackupLen))
	r.Handle("GET /backup-schedule", httpapi.Admin, m.available(m.getSchedule))
	r.Handle("PUT /backup-schedule", httpapi.Admin, m.available(m.putSchedule))
}
