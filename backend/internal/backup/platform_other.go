//go:build !linux && !darwin && !freebsd

package backup

import (
	"errors"
)

func diskAvailable(string) (int64, error) { return 0, errors.New("unsupported filesystem platform") }
func offlineLock(string) (func() error, error) {
	return nil, errors.New("unsupported offline restore platform")
}

func checkOfflineExecutor(string) error                  { return errRestoreOwner }
func copyRestoreAttributes(string, string, string) error { return errRestoreOwner }
func privateRestoreDirectory(string, string) error       { return errRestoreOwner }
