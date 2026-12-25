package supervisor

import "syscall"

// agent 被强制结束时，内核随即结束 frp，不会留下无人管理的进程。
func sysProcAttr() (*syscall.SysProcAttr, error) {
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}, nil
}
