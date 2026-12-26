package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

type shutdownRunner func(context.Context) error

func (r shutdownRunner) Routes(httpapi.Router)         {}
func (r shutdownRunner) Run(ctx context.Context) error { return r(ctx) }

func TestServeDrainsRunnersAndPreservesStopCause(t *testing.T) {
	failure := errors.New("后台任务测试错误")
	for _, tt := range []struct {
		name  string
		cause error
	}{{"restart", ErrRestart}, {"runner failure", failure}, {"ordinary cancellation", context.DeadlineExceeded}} {
		t.Run(tt.name, func(t *testing.T) {
			parent, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			ctx, cancel := context.WithCancelCause(parent)
			defer cancel(context.Canceled)
			db, err := store.Open(ctx, filepath.Join(t.TempDir(), "zfrp.db"))
			mustW3(t, err)
			defer db.Close()
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			mustW3(t, err)
			defer ln.Close()

			active, closed := make(chan struct{}), make(chan struct{})
			handler := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				close(active)
				<-r.Context().Done()
				close(closed)
			})
			allowExit, stopped := make(chan struct{}), make(chan error, 1)
			release := sync.OnceFunc(func() { close(allowExit) })
			defer release()
			waiter := shutdownRunner(func(ctx context.Context) error {
				<-ctx.Done()
				<-allowExit
				stopped <- db.PingContext(context.Background())
				return nil
			})
			modules := []httpapi.Module{waiter}
			if tt.cause == failure {
				modules = append(modules, shutdownRunner(func(ctx context.Context) error {
					select {
					case <-active:
						return failure
					case <-ctx.Done():
						return ctx.Err()
					}
				}))
			}
			var logs bytes.Buffer
			earlyClose := errors.New("后台任务退出前开始关闭数据库")
			done := make(chan error, 1)
			go func() {
				err := serveOn(ctx, cancel, ln, handler, modules, slog.New(slog.NewTextHandler(&logs, nil)), 30*time.Millisecond)
				// Same ordering as Run: only close the DB after serve returns.
				select {
				case dbErr := <-stopped:
					err = errors.Join(err, dbErr)
				default:
					err = errors.Join(err, earlyClose)
				}
				done <- errors.Join(err, db.Close())
			}()
			go func() {
				req, _ := http.NewRequestWithContext(parent, http.MethodGet, "http://"+ln.Addr().String(), nil)
				if res, err := (&http.Client{}).Do(req); err == nil {
					_, _ = io.Copy(io.Discard, res.Body)
					_ = res.Body.Close()
				}
			}()
			select {
			case <-active:
			case <-parent.Done():
				t.Fatal("慢请求未开始")
			}
			if tt.cause == ErrRestart {
				cancel(ErrRestart)
			}
			if tt.cause == context.DeadlineExceeded {
				cancel(fmt.Errorf("terminated signal received: %w", context.Canceled))
			}
			select {
			case <-closed:
			case <-parent.Done():
				t.Fatal("慢请求未在停机后取消")
			}
			select {
			case err := <-done:
				t.Fatalf("后台任务退出前 serve 已返回: %v", err)
			default:
			}
			release()
			select {
			case err := <-done:
				if errors.Is(err, earlyClose) || !errors.Is(err, tt.cause) {
					t.Fatalf("停机原因 = %v，应为 %v", err, tt.cause)
				}
			case <-time.After(time.Second):
				t.Fatal("后台任务退出后未返回")
			}
			if !bytes.Contains(logs.Bytes(), []byte("HTTP 请求未能在停机期限内完成")) {
				t.Fatal("未记录慢请求停机超时")
			}
		})
	}
}
