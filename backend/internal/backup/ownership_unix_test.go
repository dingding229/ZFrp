//go:build linux || darwin || freebsd

package backup

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestOfflineReplaysAsOriginalVolumeOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("test needs permission to chown files to a different uid")
	}
	src, dst := fixture(t), fixture(t)
	// Archive and old volume simulate a root-run CLI with a non-root panel.
	archive := filepath.Join(src.DataDir, "incoming.zfrpbak")
	must(t, os.WriteFile(archive, portable(t, src), 0o600))
	must(t, dst.DB.Close())
	p := filepath.Join(dst.DataDir, dbName)
	must(t, os.Chown(dst.DataDir, 0, 10003))
	for _, path := range []string{p, dst.KeyPath} {
		must(t, os.Chown(path, 10001, 10002))
	}
	must(t, os.Chmod(p, 0o640))
	must(t, RestoreOffline(t.Context(), dst.DataDir, archive, strings.NewReader(testPhrase), testRestoreHooks()))
	owner := func(path string, mode os.FileMode) {
		t.Helper()
		st, err := os.Stat(path)
		must(t, err)
		ids := st.Sys().(*syscall.Stat_t)
		if ids.Uid != 10001 || ids.Gid != 10002 || st.Mode().Perm() != mode {
			t.Fatalf("attributes not retained for %s: %d:%d %o", filepath.Base(path), ids.Uid, ids.Gid, st.Mode().Perm())
		}
	}
	owner(p, 0o600)
	owner(dst.KeyPath, 0o600)
	owner(filepath.Join(dst.DataDir, ".lock"), 0o600)
	previous, err := filepath.Glob(filepath.Join(dst.DataDir, "restore-previous-*"))
	must(t, err)
	if len(previous) != 1 {
		t.Fatal("previous directory missing")
	}
	owner(previous[0], 0o700)
}
