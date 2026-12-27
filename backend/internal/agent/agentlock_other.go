//go:build !linux

package agent

import "os"

func openAgentLock(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
}
func tryAgentFlock(*os.File) error { return errNoFlock }
