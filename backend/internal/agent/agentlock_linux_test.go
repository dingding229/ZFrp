package agent

import (
	"bytes"
	"errors"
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

func TestAgentLockUnsupported(t *testing.T) {
	var buf bytes.Buffer
	unlock, err := acquireAgentLock(t.Context(), filepath.Join(t.TempDir(), ".agent.lock"), slog.New(slog.NewTextHandler(&buf, nil)), time.Second,
		func(*os.File) error { return errNoFlock })
	if err != nil || unlock == nil || !strings.Contains(buf.String(), "level=WARN") {
		t.Fatalf("unsupported flock: %v, log=%q", err, buf.String())
	}
	unlock()
}
