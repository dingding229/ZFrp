//go:build linux || darwin || freebsd

package backup

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

func diskAvailable(dir string) (int64, error) {
	var info syscall.Statfs_t
	if err := syscall.Statfs(dir, &info); err != nil {
		return 0, err
	}
	return int64(info.Bavail) * int64(info.Bsize), nil
}

func offlineLock(dir string) (func() error, error) {
	path := filepath.Join(dir, ".lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	created := err == nil
	if errors.Is(err, os.ErrExist) {
		f, err = os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	}
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.New("面板仍在运行；停止面板后才能离线恢复")
		}
		return nil, err
	}
	if created {
		keep := false
		defer func() {
			if !keep {
				_ = os.Remove(path)
				_ = f.Close()
			}
		}()
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			return nil, errRestoreOwner
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return nil, errRestoreOwner
		}
		own, err := f.Stat()
		if err != nil {
			return nil, errRestoreOwner
		}
		current, ok := own.Sys().(*syscall.Stat_t)
		if !ok || (current.Uid != st.Uid || current.Gid != st.Gid) && f.Chown(int(st.Uid), int(st.Gid)) != nil {
			return nil, errRestoreOwner
		}
		keep = true
	}
	return f.Close, nil
}

// copyRestoreAttributes uses the owner of the corresponding live file, or
// the data-directory owner when no live file exists. Pass private=true for
// key files so a corrupt/insecure old key cannot make recovery unbootable.
func copyRestoreAttributes(dst, live, dir string, defaultMode os.FileMode, private bool) error {
	info, err := os.Lstat(live)
	mode := defaultMode
	if errors.Is(err, os.ErrNotExist) {
		info, err = os.Lstat(dir)
	} else if err == nil {
		if !info.Mode().IsRegular() {
			return errRestoreOwner
		}
		mode = info.Mode().Perm()
	}
	if err != nil {
		return errRestoreOwner
	}
	if private && (mode&0o077 != 0 || mode&0o400 == 0) {
		mode = defaultMode
	}
	return setRestoreOwner(dst, info, mode)
}

func setRestoreOwner(dst string, reference os.FileInfo, mode os.FileMode) error {
	source, ok := reference.Sys().(*syscall.Stat_t)
	if !ok {
		return errRestoreOwner
	}
	st, err := os.Lstat(dst)
	if err != nil {
		return errRestoreOwner
	}
	target, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return errRestoreOwner
	}
	if (source.Uid != target.Uid || source.Gid != target.Gid) && os.Chown(dst, int(source.Uid), int(source.Gid)) != nil {
		return errRestoreOwner
	}
	if st.Mode().Perm() != mode && os.Chmod(dst, mode) != nil {
		return errRestoreOwner
	}
	return nil
}

func privateRestoreDirectory(path, dir string) error {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return errRestoreOwner
	}
	return setRestoreOwner(path, info, 0o700)
}
