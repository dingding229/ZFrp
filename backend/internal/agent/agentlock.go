package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

// Allow a preceding container's 45 second stop grace period to finish.
const agentLockWait = 50 * time.Second

var (
	errAgentLockBusy = errors.New("同一数据目录已有另一个 zfrp agent 在运行，请先停止旧容器")
	errNoFlock       = errors.New("状态目录所在文件系统不支持 flock")
)

func lockAgentDir(ctx context.Context, path string, log *slog.Logger) (func(), error) {
	// Only create missing directories here. state.Open may chmod the directory;
	// defer that and all access to agent state until we have the lock.
	if err := os.MkdirAll(path, 0o700); err != nil {
		return nil, fmt.Errorf("创建状态目录: %w", err)
	}
	return acquireAgentLock(ctx, filepath.Join(path, ".agent.lock"), log, agentLockWait, tryAgentFlock)
}

func acquireAgentLock(ctx context.Context, path string, log *slog.Logger, wait time.Duration, try func(*os.File) error) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := openAgentLock(path)
	if err != nil {
		return nil, fmt.Errorf("打开 agent 锁文件: %w", err)
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		err := try(f)
		switch {
		case err == nil:
			// Closing the descriptor releases flock. Never unlink the lock file:
			// a waiter could be holding a descriptor to the old inode.
			return func() { _ = f.Close() }, nil
		case !errors.Is(err, errAgentLockBusy):
			// Some NAS/FUSE filesystems return errors other than ENOTSUP even
			// when the state directory otherwise works. Preserve startup there.
			_ = f.Close()
			log.Warn("无法使用 flock 锁定状态目录；继续启动，但无法防止重复运行，请确认没有旧容器", "error", err)
			return func() {}, nil
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-deadline.C:
			_ = f.Close()
			return nil, errAgentLockBusy
		case <-tick.C:
		}
	}
}
