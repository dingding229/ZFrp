package stats_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/app"
	"github.com/dingding229/ZFrp/backend/internal/config"
)

type startupLog struct {
	slog.Handler
	started chan string
}

func (l startupLog) Enabled(context.Context, slog.Level) bool { return true }
func (l startupLog) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l startupLog) WithGroup(string) slog.Handler            { return l }
func (l startupLog) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "面板已启动" {
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "listen" {
				l.started <- a.Value.String()
			}
			return true
		})
	}
	return nil
}

func TestAppWiresStatsRoutes(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan string, 1)
	done := make(chan error, 1)
	logger := slog.New(startupLog{slog.DiscardHandler, started})
	cfg := config.Server{Listen: "127.0.0.1:0", DataDir: t.TempDir(), SetupToken: "startup-test-token"}
	go func() { done <- app.Run(ctx, cfg, logger) }()
	var addr string
	select {
	case err := <-done:
		t.Fatalf("app failed to start: %v", err)
	case addr = <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("app startup timed out")
	}
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Timeout: 5 * time.Second}
	base := "http://" + addr + "/api/v1"
	resp, err := client.Post(base+"/auth/setup", "application/json", strings.NewReader(`{"setup_token":"startup-test-token","username":"admin","password":"test-password-for-stats"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("setup returned %d", resp.StatusCode)
	}
	for _, path := range []string{"/stats/traffic", "/stats/top?by=frps"} {
		resp, err := client.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]json.RawMessage
		err = json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || err != nil || body["effective_from"] == nil {
			t.Fatalf("%s returned %d: %s (%v)", path, resp.StatusCode, body, err)
		}
	}
}
