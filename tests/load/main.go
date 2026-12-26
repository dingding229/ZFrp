package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	_ "modernc.org/sqlite"
)

const base = "http://127.0.0.1:8080"
const work = "/load-state"
const dataDir = work + "/panel"
const socket = work + "/panel.sock"

type obj = map[string]any
type client struct{ h *http.Client }

func newClient() *client {
	jar, _ := cookiejar.New(nil)
	return &client{&http.Client{Jar: jar, Timeout: 15 * time.Second}}
}
func (c *client) do(ctx context.Context, method, path string, want int, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+"/api/v1"+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Origin", base)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.h.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer res.Body.Close()
	if res.StatusCode != want {
		var v struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(res.Body, 16<<10)).Decode(&v)
		return &httpFailure{method, path, res.StatusCode, v.Error.Code}
	}
	if out != nil {
		return json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(out)
	}
	_, err = io.Copy(io.Discard, res.Body)
	return err
}

type httpFailure struct {
	method, path string
	status       int
	code         string
}

func (e *httpFailure) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d (%s)", e.method, e.path, e.status, e.code)
}

type child struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func spawn(ctx context.Context, command, role string, env []string, output io.Writer) (*child, error) {
	cmd := exec.CommandContext(ctx, command, role)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout = output
	cmd.Stderr = output
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &child{cmd: cmd, done: make(chan struct{})}
	go func() {
		if err := cmd.Wait(); err != nil {
			log.Printf("%s exited: %v", role, err)
		}
		close(c.done)
	}()
	return c, nil
}
func (c *child) stop() {
	select {
	case <-c.done:
		return
	default:
	}
	_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGTERM)
	select {
	case <-c.done:
	case <-time.After(5 * time.Second):
		_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
		<-c.done
	}
}

type panelOut struct {
	mu      sync.Mutex
	busy    atomic.Uint64
	partial string
}

func (o *panelOut) Write(b []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	// Count reported busy errors once per complete line, not fragments or retries hidden by the driver.
	rows := strings.Split(o.partial+string(b), "\n")
	o.partial = rows[len(rows)-1]
	for _, line := range rows[:len(rows)-1] {
		lower := strings.ToLower(line)
		if strings.Contains(lower, "sqlite_busy") || strings.Contains(lower, "database is locked") {
			o.busy.Add(1)
		}
		fmt.Fprintln(os.Stdout, line)
	}
	if len(o.partial) > 1<<20 {
		o.partial = ""
	}
	return len(b), nil
}
func wait(ctx context.Context, limit time.Duration, desc string, ok func(context.Context) bool) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for ctx.Err() == nil {
		if ok(ctx) {
			return nil
		}
		pause(ctx, 250*time.Millisecond)
	}
	return fmt.Errorf("%s: %w", desc, ctx.Err())
}

type tunnel struct {
	ID           string `json:"id"`
	node, server string
	real         bool
}
type fixture struct {
	sims                 []*simulator
	tunnels              []tunnel
	instances            []string
	primary, logInstance string
	expectedFanout       int
	setupBusy, seedBusy  uint64
	agents               []*child
}

func makeFixture(ctx context.Context, a *client, mixed bool) (f fixture, err error) {
	nodes := make([]string, 100)
	for i := range nodes {
		name := fmt.Sprintf("load-%03d", i)
		role := "frpc"
		if i < 2 {
			role = "frps"
		}
		real := mixed && (i == 0 || i == 98 || i == 99)
		var enrollResp struct{ Code string }
		if err = a.do(ctx, "POST", "/enrollments", 201, obj{"node_name": name, "role": role, "allow_insecure": true}, &enrollResp); err != nil {
			return
		}
		if real {
			c, e := spawn(ctx, "/usr/local/bin/zfrp", "agent", []string{"ZFRP_PANEL_URL=" + base, "ZFRP_ALLOW_INSECURE=true", "ZFRP_ENROLL_CODE=" + enrollResp.Code, "ZFRP_AGENT_DIR=" + work + "/" + name}, os.Stdout)
			if e != nil {
				return f, e
			}
			f.agents = append(f.agents, c)
		} else {
			sim, e := enroll(ctx, a, i, name, enrollResp.Code)
			if e != nil {
				return f, e
			}
			nodes[i] = sim.id
			f.sims = append(f.sims, sim)
			go sim.run(ctx)
		}
	}
	var online map[string]string
	err = wait(ctx, 90*time.Second, "fixture enrollment online", func(ctx context.Context) bool {
		var e error
		online, e = onlineNodes(ctx, a)
		return e == nil && len(online) == 100
	})
	if err != nil {
		return
	}
	for i := range nodes {
		nodes[i] = online[fmt.Sprintf("load-%03d", i)]
		if nodes[i] == "" {
			return f, fmt.Errorf("unknown fixture node %d", i)
		}
	}
	servers := make([]string, 2)
	type created struct {
		ID string `json:"id"`
	}
	for i := range servers {
		var v created
		err = a.do(ctx, "POST", "/frps", 201, obj{"node_id": nodes[i], "name": fmt.Sprintf("load-frps-%d", i), "public_host": "127.0.0.1", "bind_addr": "127.0.0.1", "bind_port": 17000 + i}, &v)
		if err != nil {
			return
		}
		servers[i] = v.ID
		f.instances = append(f.instances, v.ID)
	}
	f.primary = servers[0]
	if mixed {
		f.primary = servers[1]
	}
	// Keep real frps restricted to the real clients. Simulated clients only report status against the other server.
	type route struct {
		id, node, server string
		real             bool
	}
	routes := make([]route, 0, 118)
	for step := range 118 {
		i := step + 2
		serverIndex := 0
		if step >= 98 {
			i = step - 96
			serverIndex = 1
		}
		real := mixed && i >= 98
		if mixed && !real {
			serverIndex = 1
		}
		if mixed && step >= 98 {
			continue
		} // simulated clients cannot create a second client of the same server in mixed mode
		var v created
		err = a.do(ctx, "POST", "/frpc", 201, obj{"node_id": nodes[i], "frps_id": servers[serverIndex]}, &v)
		if err != nil {
			return
		}
		f.instances = append(f.instances, v.ID)
		routes = append(routes, route{v.ID, nodes[i], servers[serverIndex], real})
		if servers[serverIndex] == f.primary {
			f.expectedFanout++
		}
		if !real && f.logInstance == "" {
			f.logInstance = v.ID
		}
	}
	for i := range 1000 {
		r := routes[i%len(routes)]
		if mixed && r.real && i >= len(routes) {
			r = routes[i%(len(routes)-2)]
		}
		v := tunnel{node: r.node, server: r.server, real: r.real}
		err = a.do(ctx, "POST", "/tunnels", 201, obj{"frpc_id": r.id, "name": fmt.Sprintf("load-%04d", i), "type": "tcp", "local_ip": "127.0.0.1", "local_port": 18000, "remote_port": 20000 + i, "enabled": true}, &v)
		if err != nil {
			return
		}
		f.tunnels = append(f.tunnels, v)
	}
	for _, s := range f.sims {
		if s.index >= 2 {
			continue
		}
		var ids []string
		for _, t := range f.tunnels {
			if t.server == servers[s.index] {
				ids = append(ids, t.ID)
			}
		}
		s.traffic.Store(&ids)
	}
	err = waitSynced(ctx, f.instances, 180*time.Second)
	return
}

func onlineNodes(ctx context.Context, a *client) (map[string]string, error) {
	var v struct {
		Items []struct {
			ID, Name string
			Online   bool
		}
	}
	if err := a.do(ctx, "GET", "/nodes?page_size=100", 200, nil, &v); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, n := range v.Items {
		if n.Online {
			out[n.Name] = n.ID
		}
	}
	return out, nil
}
func database(readOnly bool) (*sql.DB, error) {
	mode := "rw"
	if readOnly {
		mode = "ro"
	}
	db, err := sql.Open("sqlite", "file:"+dataDir+"/zfrp.db?mode="+mode+"&_pragma=busy_timeout(4000)&_pragma=foreign_keys(1)")
	if err == nil {
		db.SetMaxOpenConns(1)
	}
	return db, err
}
func waitSynced(ctx context.Context, ids []string, limit time.Duration) error {
	db, err := database(true)
	if err != nil {
		return err
	}
	defer db.Close()
	// All IDs are returned by the current fixture's successful creation requests.
	return wait(ctx, limit, "all instances running and desired revisions applied", func(ctx context.Context) bool {
		var count int
		err := db.QueryRowContext(ctx, "SELECT count(*) FROM instances WHERE actual_state='running' AND applied_revision=latest_revision AND applied_revision>0").Scan(&count)
		return err == nil && count == len(ids)
	})
}

func run(ctx context.Context, mode string, duration time.Duration) error {
	if err := os.Mkdir(dataDir, 0700); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	out := &panelOut{}
	token := protocol.NewSecret()
	start := func() (*child, error) {
		return spawn(ctx, "/load-bin/zfrp-panel", "server", []string{"ZFRP_LISTEN=127.0.0.1:8080", "ZFRP_SETUP_TOKEN=" + token, "ZFRP_PUBLIC_URL=" + base, "ZFRP_DATA_DIR=" + dataDir, "ZFRP_LOAD_SOCKET=" + socket}, out)
	}
	panel, err := start()
	if err != nil {
		return err
	}
	defer func() { panel.stop() }()
	ready := func(ctx context.Context) bool {
		req, _ := http.NewRequestWithContext(ctx, "GET", base+"/readyz", nil)
		r, e := http.DefaultClient.Do(req)
		if e != nil {
			return false
		}
		r.Body.Close()
		return r.StatusCode == 200
	}
	if err = wait(ctx, 30*time.Second, "panel ready", ready); err != nil {
		return err
	}
	api := newClient()
	password := protocol.NewSecret()
	if err = api.do(ctx, "POST", "/auth/setup", 201, obj{"setup_token": token, "username": "load-admin", "password": password}, nil); err != nil {
		return err
	}
	if err = api.do(ctx, "PATCH", "/settings", 200, obj{"hourly_stats_days": 90, "event_retention_days": 30, "audit_retention_days": 90}, nil); err != nil {
		return err
	}
	var trafficCheck func(context.Context) error
	if mode == "soak" {
		trafficCheck, err = startTarget()
		if err != nil {
			return err
		}
	}
	f, err := makeFixture(ctx, api, mode == "soak")
	defer func() {
		for _, child := range f.agents {
			child.stop()
		}
	}()
	if err != nil {
		return err
	}
	log.Printf("fixture online: %d nodes, %d instances, %d tunnels", 100, len(f.instances), len(f.tunnels))
	panel.stop()
	f.setupBusy = out.busy.Load()
	if err = seed(ctx, f); err != nil {
		return err
	}
	f.seedBusy = out.busy.Load() - f.setupBusy
	warmStart := time.Now().UnixMilli()
	p, err := start()
	if err != nil {
		return err
	}
	panel = p
	if err = wait(ctx, 60*time.Second, "fixture reconnected after offline seed", func(ctx context.Context) bool {
		online, e := onlineNodes(ctx, api)
		return e == nil && len(online) == 100
	}); err != nil {
		return err
	}
	db, err := database(true)
	if err != nil {
		return err
	}
	err = wait(ctx, 90*time.Second, "two frps submitting accepted traffic samples", func(ctx context.Context) bool {
		var n int
		return db.QueryRowContext(ctx, "SELECT count(*) FROM traffic_streams WHERE retired_at IS NULL AND last_sequence>=2 AND last_sampled_at>=?", warmStart).Scan(&n) == nil && n == 2
	})
	db.Close()
	if err != nil {
		return err
	}
	// The panel caps each session at four WebSockets. Use five genuine sessions
	// rather than disabling the limit in the instrumented panel.
	browserClients := []*client{api}
	for len(browserClients) < 5 {
		c := newClient()
		if err = c.do(ctx, "POST", "/auth/login", 200, obj{"username": "load-admin", "password": password}, nil); err != nil {
			return err
		}
		browserClients = append(browserClients, c)
	}
	if mode == "scale" {
		return scale(ctx, api, browserClients, f, out, func() error {
			panel.stop()
			p, e := start()
			if e == nil {
				panel = p
			}
			return e
		})
	}
	return soak(ctx, api, browserClients, f, duration, out, trafficCheck)
}

func main() {
	if os.Geteuid() != 10001 || os.Getegid() != 10001 {
		log.Fatal("load harness and real agent children must run as image user 10001:10001")
	}
	mode := flag.String("mode", "scale", "scale or soak")
	duration := flag.Duration("duration", 30*time.Minute, "soak sampling duration (excludes provisioning)")
	flag.Parse()
	if (*mode != "scale" && *mode != "soak") || *duration < time.Minute || *duration > 24*time.Hour {
		log.Fatal("invalid load mode or duration")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	timeout := 20 * time.Minute
	if *mode == "soak" {
		timeout += *duration
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ctx, abort := context.WithCancelCause(ctx)
	defer abort(nil)
	go guardDisk(ctx, abort)
	err := run(ctx, *mode, *duration)
	if ctx.Err() != nil {
		err = errors.Join(err, context.Cause(ctx))
	}
	if err != nil {
		log.Print(err)
		writeJSON("failure.json", obj{"error": err.Error()})
		os.Exit(1)
	}
}

func writeJSON(name string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(work, name)
	tmp := path + ".part"
	if err = os.WriteFile(tmp, append(b, '\n'), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
func metricsClient() *http.Client {
	return &http.Client{Timeout: 4 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
}
func wireURL() *url.URL { u, _ := url.Parse(base); return u }
