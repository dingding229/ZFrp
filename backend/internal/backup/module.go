// Package backup 创建、下载、定时执行与恢复备份。数据表：backups、backup_schedule。
package backup

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"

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

type Deps struct {
	Log      *slog.Logger
	DB       *store.DB
	Secrets  *secret.Box
	Bus      *events.Bus
	Audit    auth.Auditor
	Settings settings.Service
	DataDir  string
	KeyPath  string
	Dir      string
	Restart  func() // 请求面板优雅重启，使待恢复的数据生效
}

type Module struct{ Deps }

func New(d Deps) *Module { return &Module{d} }

// ApplyPending 在打开数据库之前调用：若存在已校验的待恢复数据，就用它替换当前数据。
func ApplyPending(dataDir string) error {
	_, err := os.Stat(filepath.Join(dataDir, pendingDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("发现待恢复的数据，但恢复功能尚未实现；请移走 " + pendingDir + " 目录后重试")
}

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /backups", httpapi.Admin, httpapi.Todo("backup.list"))
	r.Handle("POST /backups", httpapi.Admin, httpapi.Todo("backup.create"))
	r.Handle("DELETE /backups/{id}", httpapi.Admin, httpapi.Todo("backup.delete"))
	r.Handle("GET /backups/{id}/download", httpapi.Admin, httpapi.Todo("backup.download"))
	r.Handle("POST /backups/restore", httpapi.Admin, httpapi.Todo("backup.restore"), httpapi.WithMaxBody(maxBackupLen))
	r.Handle("GET /backup-schedule", httpapi.Admin, httpapi.Todo("backup.get_schedule"))
	r.Handle("PUT /backup-schedule", httpapi.Admin, httpapi.Todo("backup.update_schedule"))
}
