//go:build linux || darwin || freebsd

package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// lockDataDir 独占数据目录，进程退出或崩溃时由系统释放。
// 覆盖恢复、主密钥、迁移和运行全过程，因此两个面板不会同时使用同一份数据。
func lockDataDir(dir string) (release func() error, err error) {
	f, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("打开数据目录锁: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("数据目录 %s 正被另一个面板进程使用", dir)
		}
		return nil, fmt.Errorf("锁定数据目录: %w", err)
	}
	return f.Close, nil // 不删除锁文件，否则新旧进程可能锁住不同的文件
}
