//go:build !(linux || darwin || freebsd)

package app

import "errors"

func lockDataDir(string) (func() error, error) {
	return nil, errors.New("面板不支持在此系统上运行，请使用 Linux 或 Docker")
}
