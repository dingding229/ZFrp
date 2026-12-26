package frpc

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/store"
)

func TestStatusClientIDsUseNodeIndexAndCallerSnapshot(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "status.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	m := &Module{Deps: Deps{DB: db}}
	if err = db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO nodes(id,name,role,created_at,updated_at) VALUES ('s','server','frps',0,0),('a','first','frpc',0,0),('b','other','frpc',0,0);
    INSERT INTO instances(id,node_id,kind,name,desired_version,desired_state,deleting_at,created_at,updated_at) VALUES
    ('s1','s','frps','server one','0.72.1','running',NULL,0,0),('s2','s','frps','server two','0.72.1','running',NULL,0,0),
    ('a1','a','frpc','client one','0.72.1','stopped',NULL,0,0),('a2','a','frpc','client two','0.72.1','running',1,0,0),('b1','b','frpc','other client','0.72.1','running',NULL,0,0);
    INSERT INTO frps_servers(id,public_host,bind_port,auth_token_enc,created_at,updated_at) VALUES ('s1','localhost',7000,x'00',0,0),('s2','localhost',7001,x'00',0,0);
    INSERT INTO frpc_clients(id,node_id,frps_id,created_at,updated_at) VALUES ('a1','a','s1',0,0),('a2','a','s2',0,0),('b1','b','s1',0,0);`)
		if err != nil {
			return err
		}
		ids, err := m.StatusClientIDs(ctx, tx, "a")
		if err != nil {
			return err
		}
		slices.Sort(ids)
		if !slices.Equal(ids, []string{"a1", "a2"}) {
			t.Errorf("scoped IDs: %v", ids)
		}
		rows, err := tx.QueryContext(ctx, "EXPLAIN QUERY PLAN "+statusClientIDs, "a")
		if err != nil {
			return err
		}
		defer rows.Close()
		var index bool
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err = rows.Scan(&id, &parent, &unused, &detail); err != nil {
				return err
			}
			t.Log(detail)
			if strings.Contains(detail, "SEARCH frpc_clients USING") && strings.Contains(detail, "(node_id=?)") {
				index = true
			}
		}
		if !index {
			t.Error("SQLite did not search the node_id index")
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
}
