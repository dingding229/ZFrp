package tunnel

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/frpc"
	"github.com/dingding229/ZFrp/backend/internal/instance"
)

func TestFullStatusUsesCurrentNodeMembershipAndLeavesCrossNodeVisitorTarget(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	f.DB.SetMaxOpenConns(1)
	f.Instances = &instance.Module{Deps: instance.Deps{DB: f.DB}}
	f.Clients = &frpc.Module{Deps: frpc.Deps{DB: f.DB, Instances: f.Instances}}
	exec := func(q string) {
		t.Helper()
		if _, err := f.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO nodes(id,name,role,created_at,updated_at) VALUES ('nc','丙','frpc',0,0);
  INSERT INTO instances(id,node_id,kind,name,desired_version,desired_state,deleting_at,created_at,updated_at) VALUES
  ('s2','ns','frps','第二台服务端','0.72.1','running',NULL,0,0),('a2','na','frpc','第二台客户端','0.72.1','stopped',1,0,0);
  INSERT INTO frps_servers(id,public_host,bind_port,auth_token_enc,created_at,updated_at) VALUES ('s2','localhost',7200,x'00',0,0);
  INSERT INTO frpc_clients(id,node_id,frps_id,created_at,updated_at) VALUES ('a2','na','s2',0,0);
  INSERT INTO tunnels(id,frpc_id,frps_id,name,type,enabled,local_port,runtime_status,created_at,updated_at) VALUES
  ('a-tunnel','a','s','甲','stcp',1,9500,'running',0,0),('a-disabled','a','s','停用','stcp',0,9500,'running',0,0),
  ('a2-tunnel','a2','s2','甲二','stcp',1,9500,'running',0,0),('b-tunnel','b','s','乙','stcp',1,9500,'running',0,0);
  INSERT INTO visitors(id,frpc_id,frps_id,target_tunnel_id,name,bind_port,created_at,updated_at) VALUES ('a-to-b','a','s','b-tunnel','跨节点访问端',9900,0,0);`)
	status := func(id, want string) {
		t.Helper()
		var got string
		if err := f.DB.QueryRowContext(ctx, `SELECT runtime_status FROM tunnels WHERE id=?`, id).Scan(&got); err != nil || got != want {
			t.Fatalf("%s status = %q, want %q: %v", id, got, want, err)
		}
	}
	// An invalid foreign report and the visitor's association cannot let na
	// affect the proxy owned by nb. Both local clients are absent from this full report.
	if err := f.applyStatus(ctx, "na", protocol.InstanceStatus{Full: true, Instances: []protocol.InstanceReport{{InstanceID: "b", Kind: protocol.KindFRPC, State: protocol.StateFailed}}}); err != nil {
		t.Fatal(err)
	}
	status("a-tunnel", "offline")
	status("a2-tunnel", "offline")
	status("a-disabled", "running")
	status("b-tunnel", "running")
	var target string
	if err := f.DB.QueryRowContext(ctx, `SELECT target_tunnel_id FROM visitors WHERE id='a-to-b'`).Scan(&target); err != nil || target != "b-tunnel" {
		t.Fatalf("visitor target = %q: %v", target, err)
	}

	// Model a reassignment atomically under the existing composite foreign key.
	if err := f.DB.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `PRAGMA defer_foreign_keys=ON;
  UPDATE instances SET node_id='nc' WHERE id='a'; UPDATE frpc_clients SET node_id='nc' WHERE id='a';
  UPDATE tunnels SET runtime_status='running' WHERE id='a-tunnel';
  DELETE FROM tunnels WHERE id='a2-tunnel'; DELETE FROM instances WHERE id='a2';`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// A delayed report from the old node, including an already removed ID,
	// cannot overwrite the instance's new owner's tunnel or recreate the removed instance.
	if err := f.applyStatus(ctx, "na", protocol.InstanceStatus{Full: true, Instances: []protocol.InstanceReport{
		{InstanceID: "a", Kind: protocol.KindFRPC, State: protocol.StateStopped},
		{InstanceID: "a2", Kind: protocol.KindFRPC, State: protocol.StateStopped},
	}}); err != nil {
		t.Fatal(err)
	}
	status("a-tunnel", "running")
	status("b-tunnel", "running")
	var count int
	if err := f.DB.QueryRowContext(ctx, `SELECT count(*) FROM frpc_clients WHERE id='a2'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("removed instance count=%d: %v", count, err)
	}
	if err := f.applyStatus(ctx, "nc", protocol.InstanceStatus{Full: true}); err != nil {
		t.Fatal(err)
	}
	status("a-tunnel", "offline")
	status("b-tunnel", "running")
}
