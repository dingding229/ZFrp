//go:build windows

package frplog

import (
	"fmt"
	"os"
	"syscall"
)

func fileKey(f *os.File, _ os.FileInfo) (string, error) {
	var v syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &v); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x:%x:%x:%v", v.VolumeSerialNumber, v.FileIndexHigh, v.FileIndexLow, v.CreationTime), nil
}

// The file has already been flushed; Windows does not support fsync on directories.
func syncDirectory(string) error { return nil }
