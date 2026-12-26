//go:build linux || darwin || freebsd

package backup

import (
	"errors"
	"fmt"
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
		if os.Geteuid() == 0 {
			info, err := restoreVolumeOwner(dir)
			if err != nil {
				return nil, err
			}
			own, err := f.Stat()
			if err != nil {
				return nil, fmt.Errorf("%w: %w", errRestoreOwner, err)
			}
			if err := matchRestoreOwner(info, own, f.Chown); err != nil {
				return nil, err
			}
		}
		keep = true
	}
	return f.Close, nil
}

// The existing private key identifies the panel user even when the volume is
// owned by a different uid and access is granted through a shared group.
func restoreVolumeOwner(dir string) (os.FileInfo, error) {
	info, err := os.Lstat(filepath.Join(dir, keyName))
	if err == nil && info.Mode().IsRegular() {
		return info, nil
	}
	if err == nil || errors.Is(err, os.ErrNotExist) {
		info, err = os.Lstat(dir)
		if err == nil && info.IsDir() {
			return info, nil
		}
	}
	return nil, errRestoreOwner
}

func checkOfflineExecutor(dir string) error {
	if os.Geteuid() == 0 {
		return nil
	}
	info, err := os.Lstat(filepath.Join(dir, keyName))
	if errors.Is(err, os.ErrNotExist) {
		// With no old key, the directory owner need not be the panel user.
		return nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return errRestoreOwner
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(owner.Uid) != os.Geteuid() {
		return errRestoreOwner
	}
	return nil
}

// Both the restored database (which contains credentials) and the key must be
// private and writable by the panel, regardless of the old file's permissions.
func copyRestoreAttributes(dst, live, dir string) error {
	info, err := os.Lstat(live)
	if errors.Is(err, os.ErrNotExist) {
		info, err = restoreVolumeOwner(dir)
	} else if err == nil && !info.Mode().IsRegular() {
		return errRestoreOwner
	}
	if err != nil {
		return errRestoreOwner
	}
	return setRestoreOwner(dst, info, 0o600)
}

func matchRestoreOwner(reference, target os.FileInfo, chown func(int, int) error) error {
	source, okSource := reference.Sys().(*syscall.Stat_t)
	current, okTarget := target.Sys().(*syscall.Stat_t)
	if !okSource || !okTarget {
		return errRestoreOwner
	}
	if source.Uid != current.Uid || source.Gid != current.Gid {
		if err := chown(int(source.Uid), int(source.Gid)); err != nil {
			return fmt.Errorf("%w: %w", errRestoreOwner, err)
		}
	}
	return nil
}

func setRestoreOwner(dst string, reference os.FileInfo, mode os.FileMode) error {
	st, err := os.Lstat(dst)
	if err != nil {
		return fmt.Errorf("%w: %w", errRestoreOwner, err)
	}
	if os.Geteuid() == 0 {
		if err := matchRestoreOwner(reference, st, func(uid, gid int) error { return os.Chown(dst, uid, gid) }); err != nil {
			return err
		}
	}
	if st.Mode().Perm() != mode {
		if err := os.Chmod(dst, mode); err != nil {
			return fmt.Errorf("%w: %w", errRestoreOwner, err)
		}
	}
	return nil
}

func privateRestoreDirectory(path, dir string) error {
	if os.Geteuid() != 0 {
		// Newly created by this process with mode 0700. In particular, do
		// not chown to a shared volume's owner/group during online replay.
		return nil
	}
	info, err := restoreVolumeOwner(dir)
	if err != nil {
		return err
	}
	return setRestoreOwner(path, info, 0o700)
}
