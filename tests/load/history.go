package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// The panel locks .lock for its lifetime. Never generate fixture history against
// a live panel: the resulting artificial write contention contaminates the run.
func lockForSeed(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("fixture data directory is not offline: %w", err)
	}
	return f, nil
}

func seed(ctx context.Context, f fixture) error {
	lock, err := lockForSeed(dataDir)
	if err != nil {
		return err
	}
	defer lock.Close()
	db, err := database(false)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `CREATE TEMP TABLE load_routes(i INTEGER PRIMARY KEY, frps TEXT, node TEXT, tunnel TEXT)`); err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO load_routes VALUES(?,?,?,?)`)
	if err != nil {
		return err
	}
	for i, t := range f.tunnels {
		if _, err = stmt.ExecContext(ctx, i, t.server, t.node, t.ID); err != nil {
			stmt.Close()
			return err
		}
	}
	if err = stmt.Close(); err != nil {
		return err
	}
	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour)
	for _, table := range []string{"node_events", "audit_logs"} {
		var query string
		switch table {
		case "node_events":
			query = `INSERT INTO node_events(id,node_id,level,type,message,occurred_at,created_at)
  SELECT printf('load-event-%06d', n), node, CASE WHEN n%19=0 THEN 'warning' ELSE 'info' END,
  CASE WHEN n%19=0 THEN 'node.offline' ELSE 'node.online' END, 'Load fixture historical event', ?-n*83000, ?-n*83000
  FROM history JOIN load_routes ON i=n%1000`
		case "audit_logs":
			query = `INSERT INTO audit_logs(id,actor,action,target_type,target_id,result,created_at)
  SELECT printf('load-audit-%06d', n), 'admin', CASE WHEN n%7=0 THEN 'tunnel.create' ELSE 'tunnel.update' END,
  'tunnel',tunnel,'success',?-n*91000 FROM history JOIN load_routes ON i=n%1000`
		}
		args := []any{now.UnixMilli()}
		if table == "node_events" {
			args = append(args, now.UnixMilli())
		}
		if _, err = tx.ExecContext(ctx, `WITH RECURSIVE history(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM history WHERE n<30000) `+query, args...); err != nil {
			return fmt.Errorf("seed %s: %w", table, err)
		}
	}
	if _, err = tx.ExecContext(ctx, `WITH RECURSIVE history(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM history WHERE n<4000)
 INSERT INTO alert_events(id,rule_type,target_type,target_id,status,message,fired_at,resolved_at)
 SELECT printf('load-alert-%06d',n),'node_offline','node',node,'resolved','Load fixture historical node recovery',?-n*410000,?-n*410000+98000
 FROM history JOIN load_routes ON i=n%1000`, now.UnixMilli(), now.UnixMilli()); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	const hourly = `WITH RECURSIVE h(n) AS (VALUES(0) UNION ALL SELECT n+1 FROM h WHERE n<23)
 INSERT INTO traffic_hourly(bucket_at,frps_id,node_id,tunnel_id,bytes_in,bytes_out,max_conns)
 SELECT ?+n*3600000,frps,node,tunnel,
 3600*(40+(i*13+n*17+?*7)%900)*(1+(n BETWEEN 8 AND 19)),
 3600*(20+(i*7+n*19+?*3)%400)*(1+(n BETWEEN 8 AND 19)),1+(i+n)%12
 FROM h CROSS JOIN load_routes WHERE ?+n*3600000 < ?
 ORDER BY n,frps,tunnel`
	for i := 89; i >= 0; i-- {
		stamp := day.AddDate(0, 0, -i)
		if _, err = db.ExecContext(ctx, hourly, stamp.UnixMilli(), i, i, stamp.UnixMilli(), now.Truncate(time.Hour).UnixMilli()); err != nil {
			return fmt.Errorf("seed hourly day %d: %w", i, err)
		}
		_, err = db.ExecContext(ctx, `INSERT INTO traffic_daily(day,frps_id,node_id,tunnel_id,bytes_in,bytes_out,max_conns)
 SELECT ?,frps_id,node_id,tunnel_id,SUM(bytes_in),SUM(bytes_out),MAX(max_conns) FROM traffic_hourly
 WHERE bucket_at>=? AND bucket_at<? GROUP BY frps_id,node_id,tunnel_id
 ON CONFLICT(day,frps_id,tunnel_id) DO UPDATE SET bytes_in=traffic_daily.bytes_in+excluded.bytes_in,bytes_out=traffic_daily.bytes_out+excluded.bytes_out,max_conns=max(traffic_daily.max_conns,excluded.max_conns)`, stamp.Format(time.DateOnly), stamp.UnixMilli(), stamp.Add(24*time.Hour).UnixMilli())
		if err != nil {
			return err
		}
	}
	counts, err := retention(ctx, db)
	if err != nil {
		return err
	}
	log.Printf("historical fixture: %+v", counts)
	return writeJSON("fixture.json", counts)
}
