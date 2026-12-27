package instance

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

type stageDetachAudit struct{ err error }

func (a stageDetachAudit) Record(context.Context, store.Querier, auth.AuditEntry) error {
	return a.err
}

func TestDetachClearsStagesOnlyAfterCommit(t *testing.T) {
	m := upgradeStore(t)
	gw := node.New(node.Deps{DB: m.DB, Secrets: m.Secrets, Bus: m.Bus, Log: slog.New(slog.DiscardHandler)})
	m.Gateway, m.Nodes = gw, gw
	m.execUpgradeTest(t, "UPDATE instances SET deleting_at=1 WHERE id='i'")
	stage := applyStage{nodeID: "n", commandID: "inflight", revision: 1, stage: "downloading"}
	m.stages = map[string]applyStage{"i": stage, "other": {nodeID: "other", revision: 1}}
	request := func() *http.Request {
		r := httptest.NewRequestWithContext(t.Context(), "POST", "/nodes/n/detach", strings.NewReader(`{"confirm_name":"n"}`))
		r.Header.Set("Content-Type", "application/json")
		r.SetPathValue("id", "n")
		return r
	}
	rollback := errors.New("test audit failure")
	m.Audit = stageDetachAudit{err: rollback}
	if err := m.handleDetach(httptest.NewRecorder(), request()); !errors.Is(err, rollback) {
		t.Fatalf("expected detach transaction rollback: %v", err)
	}
	if len(m.stages) != 2 {
		t.Fatal("rollback must leave stages untouched")
	}
	m.Audit = stageDetachAudit{}
	w := httptest.NewRecorder()
	if err := m.handleDetach(w, request()); err != nil || w.Code != http.StatusNoContent {
		t.Fatalf("detach failed: %d / %v", w.Code, err)
	}
	if _, ok := m.stages["i"]; ok || len(m.stages) != 1 {
		t.Fatal("committed detach must clear only the removed instance stage")
	}
	// A committed progress callback may have been paused just before publishing.
	// Disconnecting the node cancels that callback's scope.
	oldScope, cancel := context.WithCancel(t.Context())
	cancel()
	m.publishChanges(oldScope, &change{stageID: "i", stage: stage})
	if _, ok := m.stages["i"]; ok {
		t.Fatal("late progress from a canceled connection restored a removed stage")
	}
}
