package backup

import (
	"errors"
	"strings"
	"syscall"
	"testing"
)

func TestPreMigrationSpaceErrorNamesBackupDirectory(t *testing.T) {
	dir := t.TempDir()
	for _, cause := range []error{errSpace, syscall.ENOSPC, syscall.EDQUOT} {
		err := preMigrationError(dir, cause)
		if !strings.Contains(err.Error(), "磁盘空间不足") || !strings.Contains(err.Error(), dir) || strings.Contains(err.Error(), "insufficient disk space") || !errors.Is(err, cause) {
			t.Fatalf("迁移前空间错误没有提供中文目录提示：%v", err)
		}
	}
	other := errors.New("other I/O failure")
	if preMigrationError(dir, other) != other || preMigrationError(dir, nil) != nil {
		t.Fatal("非空间错误不应被转换")
	}
}
