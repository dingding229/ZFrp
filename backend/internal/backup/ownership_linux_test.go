package backup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const (
	restoreTestUID = 10001
	restoreTestGID = 10002
	volumeTestGID  = 10003
)

func TestRestoreWithSharedVolumeOwnership(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root to construct foreign-owned volumes and launch unprivileged children")
	}
	// The Go build directory and t.TempDir parents can be private to root.
	// Copy the test binary into a traversable directory to run the real child.
	root, err := os.MkdirTemp("/tmp", "zfrp-restore-test-")
	must(t, err)
	t.Cleanup(func() { must(t, os.RemoveAll(root)) })
	must(t, os.Chmod(root, 0o755))
	binary, err := os.Executable()
	must(t, err)
	image, err := os.ReadFile(binary)
	must(t, err)
	binary = filepath.Join(root, "backup.test")
	must(t, os.WriteFile(binary, image, 0o755))
	must(t, os.Chmod(binary, 0o755))

	src := fixture(t)
	sqlExec(t, src.DB, `INSERT INTO settings VALUES ('restore-owner-test','candidate',1)`)
	archive := portable(t, src)
	wantKey, err := os.ReadFile(src.KeyPath)
	must(t, err)
	for _, tc := range []struct {
		name   string
		uid    int
		groups []uint32
	}{
		// The owner can write, but lacks membership in the volume group.
		{"different-gid-only", restoreTestUID, nil},
		// The user is not the owner and can write only via fsGroup.
		{"different-uid-and-gid-fsgroup", 0, []uint32{volumeTestGID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, operation := range []string{"startup", "offline"} {
				t.Run(operation, func(t *testing.T) {
					dst := fixture(t)
					sqlExec(t, dst.DB, `INSERT INTO settings VALUES ('restore-owner-test','live',1)`)
					oldKey, err := os.ReadFile(dst.KeyPath)
					must(t, err)
					if operation == "startup" {
						must(t, dst.stage(t.Context(), bytes.NewReader(archive), []byte(testPhrase)))
						// The old ApplyPending leaves this empty directory and the
						// published journal in place when chown fails on startup.
						must(t, os.Mkdir(filepath.Join(dst.DataDir, pendingDir, ".previous-stage"), 0o700))
					} else {
						must(t, os.WriteFile(filepath.Join(dst.DataDir, "incoming.zfrpbak"), archive, 0o600))
					}
					must(t, dst.DB.Close())
					must(t, os.Chmod(filepath.Join(dst.DataDir, dbName), 0o660))
					must(t, filepath.WalkDir(dst.DataDir, func(p string, _ os.DirEntry, err error) error {
						if err != nil {
							return err
						}
						return os.Chown(p, restoreTestUID, restoreTestGID)
					}))
					must(t, os.Chown(dst.DataDir, tc.uid, volumeTestGID))
					must(t, os.Chmod(dst.DataDir, 0o770))
					volume := filepath.Join(root, tc.name+"-"+operation)
					must(t, os.Rename(dst.DataDir, volume))
					child := "TestRestorePanelStartupChild"
					if operation == "offline" {
						child = "TestRestoreOfflineChild"
					}
					ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
					defer cancel()
					cmd := exec.CommandContext(ctx, binary, "-test.run=^"+child+"$", "-test.v")
					cmd.Dir = root
					cmd.Env = append(os.Environ(), "ZFRP_TEST_RESTORE_CHILD="+volume)
					cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{
						Uid: restoreTestUID, Gid: restoreTestGID,
						Groups: tc.groups,
					}}
					out, err := cmd.CombinedOutput()
					if err != nil {
						t.Fatalf("%s as uid %d gid %d: %v\n%s", operation, restoreTestUID, restoreTestGID, err, out)
					}
					t.Logf("%s as uid %d gid %d (volume %d:%d): %s", operation, restoreTestUID, restoreTestGID, tc.uid, volumeTestGID, out)
					for _, name := range []string{dbName, keyName, ".lock"} {
						checkRestoreFile(t, filepath.Join(volume, name), restoreTestUID, restoreTestGID, 0o600)
					}
					previous, err := filepath.Glob(filepath.Join(volume, "restore-previous-*"))
					must(t, err)
					if len(previous) != 1 {
						t.Fatalf("expected one previous directory: %v", previous)
					}
					checkRestoreFile(t, previous[0], restoreTestUID, restoreTestGID, 0o700)
					got, err := os.ReadFile(filepath.Join(previous[0], keyName))
					must(t, err)
					if !bytes.Equal(got, oldKey) {
						t.Fatal("old key not preserved")
					}
					got, err = os.ReadFile(filepath.Join(volume, keyName))
					must(t, err)
					if !bytes.Equal(got, wantKey) {
						t.Fatal("restored key does not match archive")
					}
					if _, err := os.Lstat(filepath.Join(volume, pendingDir)); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("journal was not retired: %v", err)
					}
					db, err := store.Open(t.Context(), filepath.Join(volume, dbName))
					must(t, err)
					defer db.Close()
					scalar(t, db, `SELECT value FROM settings WHERE key='restore-owner-test'`, "candidate")
				})
			}
		})
	}
}

func checkRestoreFile(t *testing.T, path string, uid, gid uint32, mode os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	must(t, err)
	ids := info.Sys().(*syscall.Stat_t)
	if ids.Uid != uid || ids.Gid != gid || info.Mode().Perm() != mode {
		t.Fatalf("%s is %d:%d %o, want %d:%d %o", filepath.Base(path), ids.Uid, ids.Gid, info.Mode().Perm(), uid, gid, mode)
	}
}

func TestRestoreOfflineChild(t *testing.T) {
	dir := os.Getenv("ZFRP_TEST_RESTORE_CHILD")
	if dir == "" {
		return
	}
	if os.Geteuid() != restoreTestUID || os.Getegid() != restoreTestGID {
		t.Fatal("offline restore must run as the unprivileged panel user")
	}
	must(t, RestoreOffline(t.Context(), dir, filepath.Join(dir, "incoming.zfrpbak"), strings.NewReader(testPhrase), testRestoreHooks()))
	_, err := secret.LoadOrCreateKey(filepath.Join(dir, keyName), false)
	must(t, err)
	db, err := store.Open(t.Context(), filepath.Join(dir, dbName))
	must(t, err)
	defer db.Close()
	sqlExec(t, db, `INSERT INTO settings VALUES ('restore-owner-write-test','ok',1)`)
}

func TestRootRestoreChownFailureKeepsLivePair(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root with CAP_CHOWN")
	}
	src, dst := fixture(t), fixture(t)
	must(t, dst.stage(t.Context(), bytes.NewReader(portable(t, src)), []byte(testPhrase)))
	must(t, dst.DB.Close())
	must(t, os.Chown(dst.KeyPath, restoreTestUID, restoreTestGID))
	dbPath := filepath.Join(dst.DataDir, dbName)
	oldDB, err := os.ReadFile(dbPath)
	must(t, err)
	oldKey, err := os.ReadFile(dst.KeyPath)
	must(t, err)

	// Linux capabilities are per thread. Drop only effective CAP_CHOWN on
	// this thread until replay returns; actual chown(2) must fail as uid 0.
	err = func() error {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		const capChown = 1 << 0
		var saved linuxTestCaps
		must(t, saved.access(syscall.SYS_CAPGET))
		if saved[0].effective&capChown == 0 {
			t.Fatal("root regression requires CAP_CHOWN")
		}
		restricted := saved
		restricted[0].effective &^= capChown
		must(t, restricted.access(syscall.SYS_CAPSET))
		defer func() { must(t, saved.access(syscall.SYS_CAPSET)) }()
		return ApplyPending(dst.DataDir)
	}()
	if !errors.Is(err, errRestoreOwner) || !errors.Is(err, syscall.EPERM) {
		t.Fatalf("expected explicit root ownership failure: %v", err)
	}
	got, err := os.ReadFile(dbPath)
	must(t, err)
	if !bytes.Equal(got, oldDB) {
		t.Fatal("live DB changed after ownership failure")
	}
	got, err = os.ReadFile(dst.KeyPath)
	must(t, err)
	if !bytes.Equal(got, oldKey) {
		t.Fatal("live key changed after ownership failure")
	}
	must(t, ApplyPending(dst.DataDir))
}

// Version 3 of the Linux capget/capset ABI stores three 64-bit capability
// sets as two consecutive 32-bit records. A zero pid selects this thread.
type linuxTestCaps [2]struct{ effective, permitted, inheritable uint32 }

func (c *linuxTestCaps) access(call uintptr) error {
	header := struct {
		version uint32
		pid     int32
	}{version: 0x20080522}
	_, _, errno := syscall.RawSyscall(call, uintptr(unsafe.Pointer(&header)), uintptr(unsafe.Pointer(c)), 0)
	if errno != 0 {
		return errno
	}
	return nil
}
