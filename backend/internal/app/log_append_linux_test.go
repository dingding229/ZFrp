//go:build linux

package app

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// appendLogW3 freezes only the real frp child of this test's agent while
// verifying its active writer and appending the test fixture. Newly created
// golib rotate writers omit O_APPEND and would overwrite external appends.
func appendLogW3(t *testing.T, agent *child, path, marker, token string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		tasks, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/children", agent.cmd.Process.Pid))
		for _, childrenFile := range tasks {
			data, _ := os.ReadFile(childrenFile)
			for _, childID := range strings.Fields(string(data)) {
				pid, err := strconv.Atoi(childID)
				if err != nil || pid <= 0 {
					continue
				}
				fds, _ := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid))
				for _, fd := range fds {
					target, e1 := os.Stat(path)
					actual, e2 := os.Stat(fmt.Sprintf("/proc/%d/fd/%s", pid, fd.Name()))
					if e1 != nil || e2 != nil || !os.SameFile(target, actual) {
						continue
					}
					if syscall.Kill(pid, syscall.SIGSTOP) != nil {
						continue
					}
					func() {
						defer syscall.Kill(pid, syscall.SIGCONT)
						until := time.Now().Add(time.Second)
						for time.Now().Before(until) {
							status, _ := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
							if strings.Contains(string(status), "State:\tT") {
								break
							}
							time.Sleep(time.Millisecond * 5)
						}
						status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
						if err != nil || !strings.Contains(string(status), "State:\tT") {
							t.Fatal("frp child did not stop for safe test append")
						}
						f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
						mustW3(t, err)
						defer f.Close()
						current, err := f.Stat()
						mustW3(t, err)
						actual, err := os.Stat(fmt.Sprintf("/proc/%d/fd/%s", pid, fd.Name()))
						mustW3(t, err)
						if !os.SameFile(current, actual) {
							t.Fatal("active log rotated while preparing test append")
						}
						info, err := os.ReadFile(fmt.Sprintf("/proc/%d/fdinfo/%s", pid, fd.Name()))
						mustW3(t, err)
						appendEnabled := false
						for _, line := range strings.Split(string(info), "\n") {
							if strings.HasPrefix(line, "flags:") {
								flags, err := strconv.ParseUint(strings.TrimSpace(strings.TrimPrefix(line, "flags:")), 8, 64)
								mustW3(t, err)
								appendEnabled = flags&uint64(syscall.O_APPEND) != 0
							}
						}
						if !appendEnabled {
							t.Fatal("frp active log writer does not use O_APPEND; refusing unsafe synthetic fixture")
						}
						_, err = fmt.Fprintf(f, "2026-01-08 01:02:03.004 [I] %s %s\n", marker, token)
						mustW3(t, err)
					}()
					return
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("could not identify the test agent's frp writer for the active log")
}
