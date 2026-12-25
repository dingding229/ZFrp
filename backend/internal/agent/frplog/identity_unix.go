//go:build unix

package frplog

import (
	"fmt"
	"os"
	"reflect"
	"syscall"
)

func fileKey(f *os.File, info os.FileInfo) (string, error) {
	s, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("log inode unavailable")
	}
	// On hosts exposing birth time through stat, disambiguate reused inodes even
	// when a replacement has the same prefix. Otherwise the persisted anchors
	// distinguish observable overwrite/truncation on the same inode.
	v := reflect.ValueOf(s).Elem()
	for _, name := range []string{"Birthtimespec", "Birthtim"} {
		if b := v.FieldByName(name); b.IsValid() {
			return fmt.Sprintf("%x:%x:%v", s.Dev, s.Ino, b.Interface()), nil
		}
	}
	if tag := birthTag(f); tag != "" {
		return fmt.Sprintf("%x:%x:%s", s.Dev, s.Ino, tag), nil
	}
	return fmt.Sprintf("%x:%x", s.Dev, s.Ino), nil
}
func syncDirectory(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
