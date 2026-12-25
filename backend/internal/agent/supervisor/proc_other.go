//go:build !linux

package supervisor

import (
	"errors"
	"syscall"
)

// 其他系统没有 Pdeathsig：agent 被强制结束后 frp 会变成无人管理的进程，因此不启动。
func sysProcAttr() (*syscall.SysProcAttr, error) {
	return nil, errors.New("只支持在 Linux 上运行 frp")
}
