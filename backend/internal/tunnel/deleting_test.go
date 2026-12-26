package tunnel

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/frpc"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

// Use the real frpc HTTP handler, instance removal and SQLite foreign keys.
// Only the agent transport is simulated: its removal result is delivered explicitly.
type removalGateway struct {
	node.Gateway
	result node.MessageHandler
}

func (g *removalGateway) Handle(typ protocol.Type, h node.MessageHandler) {
	if typ == protocol.TypeResult {
		g.result = h
	}
}
func (*removalGateway) OnConnect(node.ConnectHandler) {}
func (*removalGateway) Enqueue(_ context.Context, _ store.Querier, nodeID string, typ protocol.Type, _ any) (string, error) {
	if typ != protocol.TypeInstanceRemove || nodeID != "na" {
		return "", fmt.Errorf("unexpected command %s for %s", typ, nodeID)
	}
	return "msg_remove", nil
}

type captureDelete struct{ handler httpapi.HandlerFunc }

func (c *captureDelete) Handle(pattern string, _ httpapi.Access, h httpapi.HandlerFunc, _ ...httpapi.Option) {
	if pattern == "DELETE /frpc/{id}" {
		c.handler = h
	}
}

func removalFixture(t *testing.T) (fixture, *removalGateway, httpapi.HandlerFunc) {
	t.Helper()
	f := newFixture(t)
	if _, err := f.DB.ExecContext(f.ctx, `UPDATE instances SET latest_revision=1 WHERE id='a'`); err != nil {
		t.Fatal(err)
	}
	g := &removalGateway{}
	in := instance.New(instance.Deps{DB: f.DB, Bus: events.NewBus(), Gateway: g})
	fc := &frpc.Module{Deps: frpc.Deps{DB: f.DB, Audit: f.Audit, Instances: in}}
	f.Instances, f.Clients = in, fc
	fc.RegisterProxies(f.Module)
	routes := &captureDelete{}
	fc.Routes(routes)
	if routes.handler == nil || g.result == nil {
		t.Fatal("missing frpc delete route or agent result handler")
	}
	return f, g, routes.handler
}

func beginFrpcRemoval(ctx context.Context, h httpapi.HandlerFunc) error {
	r := httptest.NewRequestWithContext(ctx, http.MethodDelete, "/frpc/a", nil)
	r.SetPathValue("id", "a")
	w := httptest.NewRecorder()
	if err := h(w, r); err != nil {
		return err
	}
	if w.Code != http.StatusAccepted {
		return fmt.Errorf("frpc delete returned %d, want 202", w.Code)
	}
	return nil
}

func completeFrpcRemoval(f fixture, g *removalGateway) error {
	e, err := protocol.NewEnvelope("msg_removed", protocol.TypeResult, "msg_remove", nil)
	if err != nil {
		return err
	}
	return g.result(f.ctx, "na", e)
}

func visitorRequest(client, target string) visitorInput {
	return visitorInput{FrpcID: client, TunnelID: target, visitorFields: visitorFields{Name: "访问端", Enabled: true, BindAddr: "127.0.0.1", BindPort: 9500}}
}

func (f fixture) mustWrite(t *testing.T, statement string) {
	t.Helper()
	if _, err := f.DB.ExecContext(f.ctx, statement); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) assertCount(t *testing.T, want int, query string) {
	t.Helper()
	var got int
	if err := f.DB.QueryRowContext(f.ctx, query).Scan(&got); err != nil || got != want {
		t.Fatalf("%s: got %d (%v), want %d", query, got, err, want)
	}
}

func TestWritesOnDeletingFrpc(t *testing.T) {
	f, _, _ := removalFixture(t)
	tun := create(t, f, request("a", "tcp", "测试隧道", ptr(9400)))
	target := create(t, f, request("b", "stcp", "访问目标", nil))
	vin := visitorRequest("a", target.ID)
	v, err := f.visitorMutation(f.ctx, "visitor.create", "", &vin, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Represent data left by the old version; it already contains dependents.
	f.mustWrite(t, `UPDATE instances SET deleting_at=1 WHERE id='a'`)
	for _, enabled := range []bool{false, true} {
		in := request("a", "tcp", "新建隧道", ptr(9401))
		in.Enabled = enabled
		_, err := f.tunnelMutation(f.ctx, "tunnel.create", "", &in, nil)
		assertDeleting(t, err)
		_, err = f.tunnelMutation(f.ctx, "tunnel.update", tun.ID, nil, &tunnelPatch{Enabled: set(enabled)})
		assertDeleting(t, err)
		newVisitor := vin
		newVisitor.Name, newVisitor.BindPort, newVisitor.Enabled = "新建访问端", 9501, enabled
		_, err = f.visitorMutation(f.ctx, "visitor.create", "", &newVisitor, nil)
		assertDeleting(t, err)
		_, err = f.visitorMutation(f.ctx, "visitor.update", v.ID, nil, &visitorPatch{Enabled: set(enabled)})
		assertDeleting(t, err)
	}
	_, err = f.tunnelMutation(f.ctx, "tunnel.update", tun.ID, nil, &tunnelPatch{Name: set("修改隧道")})
	assertDeleting(t, err)
	_, err = f.visitorMutation(f.ctx, "visitor.update", v.ID, nil, &visitorPatch{Name: set("修改访问端")})
	assertDeleting(t, err)
	f.assertCount(t, 1, `SELECT count(*) FROM tunnels WHERE frpc_id='a' AND enabled=1 AND name='测试隧道'`)
	f.assertCount(t, 1, `SELECT count(*) FROM visitors WHERE frpc_id='a' AND enabled=1 AND name='访问端'`)

	active := create(t, f, request("b", "tcp", "正常隧道", ptr(9402)))
	for _, action := range []string{"disable", "enable", "delete"} {
		payload := fmt.Sprintf(`{"action":%q,"ids":[%q,%q]}`, action, tun.ID, active.ID)
		r := httptest.NewRequestWithContext(f.ctx, http.MethodPost, "/tunnels/batch", strings.NewReader(payload))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		if err := f.batchTunnels(w, r); err != nil {
			t.Fatal(err)
		}
		var got struct {
			Succeeded []string
			Failed    []batchFailure
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
			t.Fatalf("batch %s: status=%d, body=%s (%v)", action, w.Code, w.Body, err)
		}
		if action == "delete" {
			if len(got.Succeeded) != 2 || len(got.Failed) != 0 {
				t.Fatalf("batch delete: %+v", got)
			}
		} else if len(got.Succeeded) != 1 || got.Succeeded[0] != active.ID || len(got.Failed) != 1 || got.Failed[0].ID != tun.ID || got.Failed[0].Code != "deleting" {
			t.Fatalf("batch %s: %+v", action, got)
		}
	}
}

func assertDeleting(t *testing.T, err error) {
	t.Helper()
	expectCode(t, err, "deleting")
	if status := apierr.From(err).Status; status != http.StatusConflict {
		t.Fatalf("got status %d, want 409", status)
	}
}

type pausedAudit struct {
	auth.Auditor
	action  string
	entered chan struct{}
	resume  chan struct{}
}

func (a pausedAudit) Record(ctx context.Context, q store.Querier, e auth.AuditEntry) error {
	if e.Action == a.action {
		close(a.entered)
		<-a.resume
	}
	return a.Auditor.Record(ctx, q, e)
}

func TestCreateConcurrentWithFrpcRemoval(t *testing.T) {
	for _, child := range []string{"tunnel", "visitor"} {
		for _, first := range []string{"frpc.delete", child + ".create"} {
			t.Run(child+"/"+first+" first", func(t *testing.T) {
				f, g, deleteFRPC := removalFixture(t)
				target := create(t, f, request("b", "stcp", "访问目标", nil))
				gate := pausedAudit{Auditor: f.Audit, action: first, entered: make(chan struct{}), resume: make(chan struct{})}
				f.Audit = gate
				f.Clients.(*frpc.Module).Audit = gate
				addChild := func() (string, error) {
					if child == "visitor" {
						in := visitorRequest("a", target.ID)
						in.Enabled = false
						v, err := f.visitorMutation(f.ctx, "visitor.create", "", &in, nil)
						return v.ID, err
					}
					in := request("a", "tcp", "停用隧道", ptr(9400))
					in.Enabled = false
					v, err := f.tunnelMutation(f.ctx, "tunnel.create", "", &in, nil)
					return v.ID, err
				}
				var childID string
				deleting, adding := make(chan error, 1), make(chan error, 1)
				del := func() { deleting <- beginFrpcRemoval(f.ctx, deleteFRPC) }
				add := func() {
					var err error
					childID, err = addChild()
					adding <- err
				}
				lead, follow, leadResult := del, add, deleting
				if first != "frpc.delete" {
					lead, follow, leadResult = add, del, adding
				}
				go lead()
				select {
				case <-gate.entered: // First operation now holds the write transaction.
				case err := <-leadResult:
					t.Fatalf("first operation did not reach its write barrier: %v", err)
				}
				go follow()
				// The second request must obtain its own DB connection before
				// the first commits, rather than just running afterwards.
				deadline := time.Now().Add(2 * time.Second)
				for f.DB.Stats().InUse < 2 && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
				overlapped := f.DB.Stats().InUse == 2
				close(gate.resume)
				delErr, addErr := <-deleting, <-adding
				if !overlapped {
					t.Fatalf("requests did not overlap at SQLite: delete=%v, create=%v", delErr, addErr)
				}
				// A retry of the accepted action must no longer pause at the barrier.
				f.Audit = gate.Auditor
				f.Clients.(*frpc.Module).Audit = gate.Auditor
				if first == "frpc.delete" {
					if delErr != nil {
						t.Fatal(delErr)
					}
					assertDeleting(t, addErr)
				} else {
					if addErr != nil {
						t.Fatal(addErr)
					}
					expectCode(t, delErr, "frpc_in_use")
					f.assertCount(t, 0, `SELECT count(*) FROM instances WHERE id='a' AND deleting_at IS NOT NULL`)
					var err error
					if child == "visitor" {
						_, err = f.visitorMutation(f.ctx, "visitor.delete", childID, nil, nil)
					} else {
						_, err = f.tunnelMutation(f.ctx, "tunnel.delete", childID, nil, nil)
					}
					if err != nil {
						t.Fatal(err)
					}
					if err := beginFrpcRemoval(f.ctx, deleteFRPC); err != nil {
						t.Fatal(err)
					}
				}
				if err := completeFrpcRemoval(f, g); err != nil {
					t.Fatal(err)
				}
				f.assertCount(t, 0, `SELECT count(*) FROM frpc_clients WHERE id='a'`)
				f.assertCount(t, 0, `SELECT count(*) FROM instances WHERE id='a'`)
			})
		}
	}
}

func TestCleanupUnblocksFrpcRemoval(t *testing.T) {
	f, g, deleteFRPC := removalFixture(t)
	target := create(t, f, request("a", "stcp", "残留隧道", nil))
	in := visitorRequest("a", target.ID)
	standalone, err := f.visitorMutation(f.ctx, "visitor.create", "", &in, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, client := range []string{"a", "b"} {
		in := visitorRequest(client, target.ID)
		in.Name, in.BindPort = "随隧道删除", 9501+i
		if _, err := f.visitorMutation(f.ctx, "visitor.create", "", &in, nil); err != nil {
			t.Fatal(err)
		}
	}
	f.mustWrite(t, `UPDATE instances SET deleting_at=1,remove_command_id='msg_remove' WHERE id='a'; UPDATE instances SET deploy_request=0 WHERE id IN ('a','b')`)
	if err := completeFrpcRemoval(f, g); err == nil {
		t.Fatal("legacy dependents must block the removal result via foreign keys")
	}
	expectCode(t, beginFrpcRemoval(f.ctx, deleteFRPC), "frpc_in_use")
	if _, err := f.visitorMutation(f.ctx, "visitor.delete", standalone.ID, nil, nil); err != nil {
		t.Fatal(err)
	}
	f.assertCount(t, 2, `SELECT count(*) FROM visitors`)
	if _, err := f.tunnelMutation(f.ctx, "tunnel.delete", target.ID, nil, nil); err != nil {
		t.Fatal(err)
	}
	f.assertCount(t, 0, `SELECT count(*) FROM visitors`)
	f.assertCount(t, 0, `SELECT deploy_request FROM instances WHERE id='a'`)
	f.assertCount(t, 1, `SELECT deploy_request FROM instances WHERE id='b'`)
	if err := beginFrpcRemoval(f.ctx, deleteFRPC); err != nil {
		t.Fatal(err)
	}
	if err := completeFrpcRemoval(f, g); err != nil {
		t.Fatal(err)
	}
	f.assertCount(t, 0, `SELECT count(*) FROM frpc_clients WHERE id='a'`)
	f.assertCount(t, 0, `SELECT count(*) FROM instances WHERE id='a'`)
}

func TestGroupUpdateCannotChangeMemberOnDeletingFrpc(t *testing.T) {
	f, _, _ := removalFixture(t)
	in := request("a", "tcp", "停用组成员", ptr(9400))
	in.LBGroup, in.Enabled = "shared", false
	create(t, f, in)
	in.FrpcID, in.Name, in.Enabled = "b", "正常组成员", true
	active := create(t, f, in)
	f.mustWrite(t, `UPDATE instances SET deleting_at=1 WHERE id='a'`)
	p := tunnelPatch{ApplyToGroup: set(true), RemotePort: set(ptr(9401))}
	_, err := f.tunnelMutation(f.ctx, "tunnel.update", active.ID, nil, &p)
	assertDeleting(t, err)
	f.assertCount(t, 2, `SELECT count(*) FROM tunnels WHERE remote_port=9400`)
}
