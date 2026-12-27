package agent

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestAgentLockBusyThenAcquire(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".agent.lock")
	log := slog.New(slog.DiscardHandler)
	f, err := openAgentLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := tryAgentFlock(f); err != nil {
		t.Fatal(err)
	}
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_GETFD, 0)
	if errno != 0 || flags&syscall.FD_CLOEXEC == 0 {
		t.Fatalf("lock descriptor can leak to frp: flags=%d, err=%v", flags, errno)
	}
	if _, err := acquireAgentLock(t.Context(), path, log, time.Millisecond, tryAgentFlock); !errors.Is(err, errAgentLockBusy) {
		t.Fatalf("busy lock: %v", err)
	}
	probed := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-probed
		_ = f.Close()
	}()
	unlock, err := acquireAgentLock(t.Context(), path, log, time.Second, func(candidate *os.File) error {
		err := tryAgentFlock(candidate)
		select {
		case probed <- struct{}{}:
		default:
		}
		return err
	})
	<-done
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}

func TestAgentLockFlockErrorsAllowStartup(t *testing.T) {
	for _, code := range []syscall.Errno{
		syscall.EOPNOTSUPP, syscall.ENOSYS, syscall.ENOLCK,
		syscall.EINVAL, syscall.EPERM, syscall.EACCES, syscall.EIO,
	} {
		t.Run(fmt.Sprintf("errno-%d", code), func(t *testing.T) {
			var buf bytes.Buffer
			tries := 0
			unlock, err := acquireAgentLock(t.Context(), filepath.Join(t.TempDir(), ".agent.lock"), slog.New(slog.NewTextHandler(&buf, nil)), time.Second,
				func(*os.File) error { tries++; return code })
			if err != nil || unlock == nil || tries != 1 || !strings.Contains(buf.String(), "level=WARN") ||
				!strings.Contains(buf.String(), "无法防止重复运行，请确认没有旧容器") || !strings.Contains(buf.String(), code.Error()) {
				t.Fatalf("flock error %v: err=%v, tries=%d, log=%q", code, err, tries, buf.String())
			}
			unlock()
		})
	}
}
