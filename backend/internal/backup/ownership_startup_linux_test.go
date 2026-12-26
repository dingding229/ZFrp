package backup_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/app"
	"github.com/dingding229/ZFrp/backend/internal/config"
)

// The internal backup test invokes this in its unprivileged subprocess, using
// the production app.Run startup path and an actual readiness HTTP request.
func TestRestorePanelStartupChild(t *testing.T) {
	dir := os.Getenv("ZFRP_TEST_RESTORE_CHILD")
	if dir == "" {
		return
	}
	if os.Geteuid() != 10001 || os.Getegid() != 10002 {
		t.Fatal("panel startup must run as the unprivileged panel user")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	listen := make(chan string, 1)
	log := slog.New(slog.NewJSONHandler(startupLog{listen}, nil))
	done := make(chan error, 1)
	cfg := config.Server{
		DataDir:    dir,
		Listen:     "127.0.0.1:0",
		SetupToken: "restore-test-fixture",
	}
	go func() { done <- app.Run(ctx, cfg, log) }()
	var addr string
	select {
	case err := <-done:
		t.Fatalf("panel exited instead of applying the pending restore: %v", err)
	case addr = <-listen:
	case <-ctx.Done():
		t.Fatal("panel did not start")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/readyz", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("panel not ready: %d", res.StatusCode)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type startupLog struct{ listen chan<- string }

func (w startupLog) Write(p []byte) (int, error) {
	var entry struct{ Msg, Listen string }
	if err := json.Unmarshal(p, &entry); err == nil && entry.Msg == "面板已启动" && entry.Listen != "" {
		w.listen <- entry.Listen
	}
	return len(p), nil
}
