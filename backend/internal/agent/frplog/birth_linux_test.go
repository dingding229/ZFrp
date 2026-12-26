package frplog

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLinuxInodeTagSurvivesRenameNotReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "frp.log")
	put(t, path, "same log text\n")
	tag := func(p string) string {
		t.Helper()
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		return birthTag(f)
	}
	old := tag(path)
	if old == "" {
		t.Skip("filesystem has no user xattrs")
	}
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	put(t, path, "same log text\n")
	if tag(path+".1") != old {
		t.Fatal("renaming changed identity")
	}
	if n := tag(path); n == "" || n == old {
		t.Fatal("replacement reused identity")
	}
}
