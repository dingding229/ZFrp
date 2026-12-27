package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestContainerServerHealth(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status  int
		healthy bool
	}{{200, true}, {302, false}, {503, false}} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/readyz" {
				t.Errorf("wrong readiness path: %s", r.URL.Path)
			}
			w.Header().Set("Location", "/")
			w.WriteHeader(tc.status)
		}))
		err := serverHealth(t.Context(), s.Listener.Addr().String())
		s.Close()
		if (err == nil) != tc.healthy {
			t.Errorf("HTTP %d: %v", tc.status, err)
		}
	}
}

func TestContainerAgentHealth(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := agentHealth(dir); err == nil {
		t.Fatal("missing identity appeared healthy")
	}
	for _, tc := range []struct {
		identity string
		healthy  bool
	}{
		{`{"enrolling":{"secret":"pending"}}`, false},
		{`{"node_id":"nod_test"}`, false},
		{`invalid`, false},
		{`{"node_id":"nod_test","secret":"test"}`, true},
	} {
		if err := os.WriteFile(filepath.Join(dir, "identity.json"), []byte(tc.identity), 0600); err != nil {
			t.Fatal(err)
		}
		if err := agentHealth(dir); (err == nil) != tc.healthy {
			t.Errorf("health = %v, expected healthy=%v", err, tc.healthy)
		}
	}
}
