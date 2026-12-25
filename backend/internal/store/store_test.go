package store

import (
	"context"
	"database/sql"
	"io/fs"
	"path/filepath"
	"sync"
	"testing"
	"testing/fstest"
	"time"
)

func open(t *testing.T) *DB {
	t.Helper()
	// 路径含空格与特殊字符，确认 DSN 转义正确。
	db, err := Open(t.Context(), filepath.Join(t.TempDir(), "a b?#.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestMigrateIsRepeatable(t *testing.T) {
	db := open(t)
	n, err := db.Migrate(t.Context())
	if err != nil || n == 0 {
		t.Fatalf("首次迁移 n=%d err=%v", n, err)
	}
	if n, err = db.Migrate(t.Context()); err != nil || n != 0 {
		t.Fatalf("重复迁移 n=%d err=%v", n, err)
	}
	rows, err := db.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Fatal("存在外键问题")
	}
}

func TestMigrateGuards(t *testing.T) {
	file := func(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s)} }
	db := open(t)
	ctx := t.Context()
	base := fstest.MapFS{"0100_a.sql": file("CREATE TABLE a (x);")}
	if _, err := db.migrateFS(ctx, base); err != nil {
		t.Fatal(err)
	}
	// 后合并的较小编号仍会执行。
	if n, err := db.migrateFS(ctx, fstest.MapFS{"0100_a.sql": base["0100_a.sql"], "0050_b.sql": file("CREATE TABLE b (x);")}); err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	for name, fsys := range map[string]fstest.MapFS{
		"内容被改":  {"0100_a.sql": file("CREATE TABLE z (x);"), "0050_b.sql": file("CREATE TABLE b (x);")},
		"未知迁移":  {"0100_a.sql": base["0100_a.sql"]},
		"编号重复":  {"0100_a.sql": base["0100_a.sql"], "0100_c.sql": file("")},
		"文件名无效": {"x.sql": file("")},
	} {
		if _, err := db.migrateFS(ctx, fsys); err == nil {
			t.Errorf("%s: 应报错", name)
		}
	}
}

// 多个独立连接（相当于多个进程）同时迁移同一个新数据库，每个迁移只能执行一次。
func TestMigrateConcurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	total := make(chan int, 8)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range cap(total) {
		db, err := Open(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		wg.Go(func() {
			<-start
			n, err := db.Migrate(t.Context())
			if err != nil {
				t.Error(err)
			}
			total <- n
		})
	}
	close(start)
	wg.Wait()
	close(total)
	sum := 0
	for n := range total {
		sum += n
	}
	all, err := loadMigrations(mustSub(t))
	if err != nil || sum != len(all) {
		t.Fatalf("共执行 %d 次，应为 %d；err=%v", sum, len(all), err)
	}
}

func mustSub(t *testing.T) fs.FS {
	t.Helper()
	sub, err := fs.Sub(embedded, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	return sub
}

// 旧程序在等待写锁期间，新程序提交了它不认识的迁移：旧程序必须报错，而不是当作成功。
func TestMigrateSeesConcurrentUnknown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	file := func(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s)} }
	base := fstest.MapFS{"0001_a.sql": file("CREATE TABLE a (x);")}
	newer := fstest.MapFS{"0001_a.sql": base["0001_a.sql"], "0002_b.sql": file("CREATE TABLE b (x);")}
	old, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	other, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	done := make(chan error, 1)
	err = other.Tx(t.Context(), func(tx *sql.Tx) error { // 持有写锁时启动旧程序
		go func() { _, err := old.migrateFS(context.Background(), base); done <- err }()
		time.Sleep(100 * time.Millisecond)
		all, err := loadMigrations(newer)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, checksum TEXT NOT NULL, applied_at INTEGER NOT NULL) STRICT`); err != nil {
			return err
		}
		for _, m := range all {
			if _, err := tx.Exec(m.sql); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO schema_migrations VALUES (?, ?, ?, 0)`, m.version, m.name, m.checksum); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("应发现未知迁移")
	}
}

// 失败的迁移必须整体回滚，不留半张表。
func TestMigrateRollsBack(t *testing.T) {
	db := open(t)
	_, err := db.migrateFS(t.Context(), fstest.MapFS{"0001_x.sql": {Data: []byte("CREATE TABLE half (x); SELECT nope;")}})
	if err == nil {
		t.Fatal("应报错")
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_schema WHERE name = 'half'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("n=%d err=%v", n, err)
	}
}

// 验证数据库层面的关键约束。
func TestSchemaConstraints(t *testing.T) {
	db := open(t)
	if _, err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	must := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	reject := func(why, q string) {
		t.Helper()
		if _, err := db.Exec(q); err == nil {
			t.Errorf("应拒绝：%s", why)
		}
	}
	must(`INSERT INTO nodes (id,name,role,created_at,updated_at) VALUES ('n1','a','hybrid',0,0),('n2','b','frpc',0,0)`)
	must(`INSERT INTO instances (id,node_id,kind,name,desired_version,created_at,updated_at) VALUES
		('s1','n1','frps','s1','0.72.1',0,0),('s2','n1','frps','s2','0.72.1',0,0),
		('c1','n2','frpc','c1','0.72.1',0,0),('c2','n2','frpc','c2','0.72.1',0,0)`)
	must(`INSERT INTO frps_servers (id,public_host,bind_port,auth_token_enc,created_at,updated_at) VALUES
		('s1','h',7000,x'00',0,0),('s2','h',7001,x'00',0,0)`)
	reject("frpc 的节点与实例不一致", `INSERT INTO frpc_clients (id,node_id,frps_id,created_at,updated_at) VALUES ('c1','n1','s1',0,0)`)
	reject("frpc 实例不能登记为 frps", `INSERT INTO frps_servers (id,public_host,bind_port,auth_token_enc,created_at,updated_at) VALUES ('c1','h',7000,x'00',0,0)`)
	must(`INSERT INTO frpc_clients (id,node_id,frps_id,created_at,updated_at) VALUES ('c1','n2','s1',0,0),('c2','n2','s2',0,0)`)

	tunnel := func(id, frpc, frps, typ, port, group string) string {
		return `INSERT INTO tunnels (id,frpc_id,frps_id,name,type,local_port,remote_port,lb_group,created_at,updated_at)
			VALUES ('` + id + `','` + frpc + `','` + frps + `','` + id + `','` + typ + `',80,` + port + `,'` + group + `',0,0)`
	}
	must(tunnel("t1", "c1", "s1", "tcp", "9000", ""))
	reject("同一 frps 的 TCP 端口重复", tunnel("t2", "c1", "s1", "tcp", "9000", ""))
	must(tunnel("t3", "c1", "s1", "udp", "9000", ""))
	must(tunnel("t4", "c2", "s2", "tcp", "9000", ""))
	must(tunnel("t5", "c1", "s1", "tcp", "9001", "g"))
	must(tunnel("t6", "c1", "s1", "tcp", "9001", "g"))
	reject("frps 与 frpc 不匹配", tunnel("t7", "c1", "s2", "tcp", "9100", ""))
	reject("tcp 缺少远程端口", tunnel("t8", "c1", "s1", "tcp", "NULL", ""))
	reject("http 不应有远程端口", tunnel("t9", "c1", "s1", "http", "80", ""))
	must(tunnel("t10", "c1", "s1", "stcp", "NULL", ""))
	reject("访问端与目标隧道不在同一 frps", `INSERT INTO visitors (id,frpc_id,frps_id,target_tunnel_id,name,bind_port,created_at,updated_at) VALUES ('v1','c2','s2','t10','v',1000,0,0)`)
	reject("仍有实例的节点不能删除", `DELETE FROM nodes WHERE id = 'n2'`)
	reject("仍有 frpc 的 frps 不能删除", `DELETE FROM instances WHERE id = 's1'`)
}
