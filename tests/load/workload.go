package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coder/websocket"
	p "github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

type browsers struct {
	active                    atomic.Int32
	confirmed, chunks, events atomic.Uint64
	lastError                 atomic.Pointer[string]
	logs                      []logSubscription
}

func (b *browsers) connect(ctx context.Context, a *client, id string, health *logSubscription) error {
	headers := http.Header{"Origin": {base}}
	for _, cookie := range a.h.Jar.Cookies(wireURL()) {
		headers.Add("Cookie", cookie.String())
	}
	dial, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c, res, err := websocket.Dial(dial, base+"/api/v1/ws", &websocket.DialOptions{HTTPHeader: headers})
	if err != nil {
		if res != nil {
			return fmt.Errorf("browser handshake HTTP %d", res.StatusCode)
		}
		return err
	}
	defer c.CloseNow()
	c.SetReadLimit(4 << 20)
	type message struct {
		Type, Topic string
		RequestID   string `json:"request_id"`
		Data        json.RawMessage
		Error       struct{ Code string }
	}
	var m message
	if err = wsRead(ctx, c, &m); err != nil {
		return err
	}
	if m.Type != "ready" {
		return fmt.Errorf("browser expected ready, got %s", m.Type)
	}
	logTopic := "logs:" + id
	requestID := messageID()
	if err = wsWrite(ctx, c, obj{"type": "subscribe", "request_id": requestID, "topics": []string{logTopic, "node.changed", "instance.changed", "tunnel.changed", "revision.changed", "traffic.updated", "alert.changed", "node.event"}}); err != nil {
		return err
	}
	subscribed := false
	defer func() {
		if subscribed {
			health.setOnline(time.Now(), false)
			b.active.Add(-1)
		}
	}()
	for {
		_, raw, e := c.Read(ctx)
		if e != nil {
			return e
		}
		m = message{}
		if e = json.Unmarshal(raw, &m); e != nil {
			return e
		}
		if m.Type == "subscribed" && m.Topic == logTopic && m.RequestID == requestID && !subscribed {
			subscribed = true
			health.setOnline(time.Now(), true)
			b.active.Add(1)
			b.confirmed.Add(1)
		}
		if m.Topic == logTopic && m.Type == "event" {
			if subscribed {
				var chunk p.LogChunk
				if err := json.Unmarshal(m.Data, &chunk); err != nil {
					return fmt.Errorf("decode browser log event: %w", err)
				}
				health.observe(time.Now(), chunk.Lines)
				b.chunks.Add(1)
			}
		} else if m.Type == "event" {
			b.events.Add(1)
		}
		if m.Type == "error" && m.Topic == logTopic {
			return fmt.Errorf("browser logs subscription failed: %s", m.Error.Code)
		}
	}
}
func initBrowsers(ctx context.Context, clients []*client, id string) (*browsers, error) {
	b := &browsers{logs: make([]logSubscription, len(clients))}
	started := time.Now()
	for i, a := range clients {
		health := &b.logs[i]
		health.started, health.offlineSince = started, started
		go func() {
			for ctx.Err() == nil {
				if err := b.connect(ctx, a, id, health); err != nil {
					msg := err.Error()
					b.lastError.Store(&msg)
				}
				pause(ctx, 500*time.Millisecond)
			}
		}()
	}
	err := wait(ctx, 15*time.Second, "five active browser log subscriptions", func(context.Context) bool { return b.active.Load() == 5 })
	if err != nil {
		if latest := b.lastError.Load(); latest != nil {
			return b, fmt.Errorf("%w (active: %d, last browser error: %s)", err, b.active.Load(), *latest)
		}
	}
	return b, err
}

type testCase struct{ name, path string }

func endpoints(f fixture) []testCase {
	dayAgo := url.QueryEscape(time.Now().UTC().Add(-24 * time.Hour).Format(time.RFC3339))
	weekAgo := url.QueryEscape(time.Now().UTC().Add(-7 * 24 * time.Hour).Format(time.RFC3339))
	return []testCase{{"overview", "/overview"}, {"nodes", "/nodes?page_size=100"}, {"frps", "/frps?page_size=100"}, {"frpc", "/frpc?page_size=100"}, {"instances", "/instances?page_size=100"}, {"tunnels", "/tunnels?page_size=100"}, {"events", "/events?page_size=100"}, {"audit", "/audit-logs?page_size=100"}, {"traffic-hour", "/stats/traffic?granularity=hour&from=" + dayAgo}, {"traffic-day", "/stats/traffic?granularity=day&from=" + weekAgo}, {"traffic-top", "/stats/top?from=" + dayAgo}, {"logs", "/instances/" + f.logInstance + "/logs?limit=100"}, {"alert-rules", "/alert-rules?page_size=100"}, {"alert-events", "/alert-events?page_size=100"}, {"alert-channels", "/alert-channels"}}
}

type latency struct {
	Requests     int     `json:"requests"`
	P50          float64 `json:"p50_ms"`
	P95          float64 `json:"p95_ms"`
	P99          float64 `json:"p99_ms"`
	Errors       int     `json:"errors"`
	ServerErrors int     `json:"http_5xx"`
	FirstError   string  `json:"first_error,omitempty"`
}

func measure(ctx context.Context, a *client, f fixture, rounds int) (map[string]latency, error) {
	result := map[string]latency{}
	var mu sync.Mutex
	// Five in-flight requests, independent sets, each endpoint measured the same number of times.
	var wg sync.WaitGroup
	cases := endpoints(f)
	for i := range cases {
		wg.Go(func() {
			tc := cases[i]
			values := make([]float64, 0, rounds)
			var l latency
			for range rounds {
				if ctx.Err() != nil {
					break
				}
				start := time.Now()
				e := a.do(ctx, "GET", tc.path, 200, nil, nil)
				values = append(values, ms(time.Since(start)))
				if e != nil {
					l.Errors++
					if l.FirstError == "" {
						l.FirstError = e.Error()
					}
					var h *httpFailure
					if errors.As(e, &h) && h.status >= 500 {
						l.ServerErrors++
					}
				}
				pause(ctx, 12*time.Millisecond)
			}
			slices.Sort(values)
			l.Requests = len(values)
			l.P50 = percentile(values, 50)
			l.P95 = percentile(values, 95)
			l.P99 = percentile(values, 99)
			mu.Lock()
			result[tc.name] = l
			mu.Unlock()
		})
		if i%5 == 4 {
			wg.Wait()
		}
	}
	wg.Wait()
	return result, ctx.Err()
}
func percentile(sorted []float64, p int) float64 {
	if len(sorted) == 0 {
		return 0
	}
	return sorted[(len(sorted)*p+99)/100-1]
}
func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func scale(ctx context.Context, a *client, browserClients []*client, f fixture, out *panelOut, restart func() error) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	b, err := initBrowsers(ctx, browserClients, f.logInstance)
	if err != nil {
		return err
	}
	mc := metricsClient()
	defer mc.CloseIdleConnections()
	var failures []error
	busyBefore := out.busy.Load()
	report := obj{"nodes": len(f.sims), "instances": len(f.instances), "tunnels": len(f.tunnels), "sqlite_busy_topology_log_lines": f.setupBusy, "sqlite_busy_offline_seed_log_lines": f.seedBusy, "sqlite_busy_before_scale_log_lines": busyBefore}
	defer func() {
		report["sqlite_busy_log_lines"] = out.busy.Load()
		report["sqlite_busy_scale_phase_log_lines"] = out.busy.Load() - busyBefore
		report["browser_confirmed"] = b.confirmed.Load()
		report["browser_log_events"] = b.chunks.Load()
		report["browser_change_events"] = b.events.Load()
		if err := writeJSON("scale.json", report); err != nil {
			log.Print(err)
		}
	}()
	idle1, err := snapshot(ctx, mc)
	if err != nil {
		return err
	}
	idleLast := idle1
	idleRSS := idle1["rss_bytes"]
	var idleCPU []float64
	for range 3 {
		pause(ctx, 30*time.Second)
		next, e := snapshot(ctx, mc)
		if e != nil {
			return e
		}
		idleCPU = append(idleCPU, cpuPct(idleLast, next))
		idleRSS = max(idleRSS, next["rss_bytes"])
		idleLast = next
	}
	cpu := cpuPct(idle1, idleLast)
	report["quiescent_cpu_pct_single_core"] = cpu
	report["quiescent_30s_cpu_pct_windows"] = idleCPU
	report["quiescent_max_sample_rss_bytes"] = idleRSS
	report["quiescent_before"] = idle1
	report["quiescent_after"] = idleLast
	if cpu >= 5 || idleRSS >= 300_000_000 {
		failures = append(failures, fmt.Errorf("quiescent budget: CPU %.2f%% (limit 5%%), RSS %.1f MB (limit 300 MB)", cpu, float64(idleRSS)/1e6))
	}
	// Profile a separate idle window, to keep profiler overhead out of the CPU gate.
	if err := idleProfile(ctx, mc.Transport); err != nil {
		report["idle_profile_error"] = err.Error()
		failures = append(failures, err)
	}
	activeStart, err := snapshot(ctx, mc)
	if err != nil {
		return err
	}
	result, err := measure(ctx, a, f, 100)
	if err != nil {
		return err
	}
	activeEnd, err := snapshot(ctx, mc)
	if err != nil {
		return err
	}
	report["during_http_begin"] = activeStart
	report["during_http_end"] = activeEnd
	report["during_http_cpu_pct_single_core"] = cpuPct(activeStart, activeEnd)
	report["http"] = result
	for name, r := range result {
		if r.Errors > 0 || r.P95 >= 500 || r.Requests != 100 {
			failures = append(failures, fmt.Errorf("%s: p95 %.1f ms, errors %d/%d", name, r.P95, r.Errors, r.Requests))
		}
	}
	ids := make([]string, 100)
	for i := range ids {
		ids[i] = f.tunnels[i].ID
	}
	var batch struct{ Succeeded, Failed []json.RawMessage }
	start := time.Now()
	err = a.do(ctx, "POST", "/tunnels/batch", 200, obj{"action": "disable", "ids": ids}, &batch)
	report["disable_100_ms"] = ms(time.Since(start))
	report["disabled_count"] = len(batch.Succeeded)
	if err != nil || len(batch.Succeeded) != 100 || len(batch.Failed) != 0 {
		failures = append(failures, fmt.Errorf("disable batch incomplete: %d/100: %w", len(batch.Succeeded), err))
	}
	if err = waitSynced(ctx, f.instances, 60*time.Second); err != nil {
		failures = append(failures, err)
	}
	report["disable_100_converged_ms"] = ms(time.Since(start))
	before := applies(f.sims)
	start = time.Now()
	err = a.do(ctx, "PATCH", "/frps/"+f.primary, 200, obj{"bind_port": 17100}, nil)
	report["frps_patch_ms"] = ms(time.Since(start))
	if err != nil {
		failures = append(failures, err)
	} else {
		err = wait(ctx, 60*time.Second, "frps fanout command acknowledgements", func(context.Context) bool { return applies(f.sims)-before >= uint64(f.expectedFanout+1) })
		if err != nil {
			failures = append(failures, err)
		}
		if err = waitSynced(ctx, f.instances, 30*time.Second); err != nil {
			failures = append(failures, err)
		}
	}
	report["fanout_applies"] = applies(f.sims) - before
	report["fanout_expected_min"] = f.expectedFanout + 1
	report["fanout_converged_ms"] = ms(time.Since(start))
	start = time.Now()
	err = restart()
	if err != nil {
		return err
	}
	err = wait(ctx, 60*time.Second-time.Since(start), "after restart all 100 online", func(ctx context.Context) bool { n, e := onlineNodes(ctx, a); return e == nil && len(n) == 100 })
	report["restart_online_ms"] = ms(time.Since(start))
	report["restart_all_online"] = err == nil
	if err != nil {
		failures = append(failures, err)
	}
	if err = wait(ctx, 15*time.Second, "five browser log subscriptions restored", func(context.Context) bool {
		return b.active.Load() == 5 && b.confirmed.Load() >= 10 && b.chunks.Load() > 0
	}); err != nil {
		failures = append(failures, err)
	}
	for _, s := range f.sims[:10] {
		s.disconnect.Store(time.Now().Add(4 * time.Second).UnixNano())
	}
	err = wait(ctx, 15*time.Second, "10 percent disconnect observed", func(context.Context) bool {
		n := 0
		for _, s := range f.sims[:10] {
			if !s.connected.Load() {
				n++
			}
		}
		return n == 10
	})
	if err != nil {
		failures = append(failures, err)
	}
	err = wait(ctx, 20*time.Second, "10 percent restored", func(ctx context.Context) bool { n, e := onlineNodes(ctx, a); return e == nil && len(n) == 100 })
	if err != nil {
		failures = append(failures, err)
	}
	last, err := snapshot(ctx, mc)
	if err != nil {
		return err
	}
	report["post_restart"] = last
	if len(failures) > 0 {
		messages := []string{}
		for _, e := range failures {
			messages = append(messages, e.Error())
		}
		report["failures"] = messages
	}
	return errors.Join(failures...)
}
func applies(sim []*simulator) uint64 {
	var n uint64
	for _, s := range sim {
		n += s.applies.Load()
	}
	return n
}
func idleProfile(ctx context.Context, rt http.RoundTripper) error {
	c := &http.Client{Timeout: 38 * time.Second, Transport: rt}
	req, err := http.NewRequestWithContext(ctx, "GET", "http://localhost/cpu-profile", nil)
	if err != nil {
		return err
	}
	r, err := c.Do(req)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		return fmt.Errorf("idle CPU profile HTTP %d", r.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024+1))
	if err != nil {
		return err
	}
	if len(raw) < 2 || len(raw) > 4*1024*1024 || raw[0] != 0x1f || raw[1] != 0x8b {
		return fmt.Errorf("idle CPU profile is not valid gzip or exceeds its budget")
	}
	return os.WriteFile(filepath.Join(work, "idle.cpu.pprof"), raw, 0600)
}

func snapshot(ctx context.Context, c *http.Client) (map[string]uint64, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://localhost/metrics", nil)
	r, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		return nil, fmt.Errorf("metrics HTTP %d", r.StatusCode)
	}
	var v map[string]uint64
	err = json.NewDecoder(r.Body).Decode(&v)
	if err != nil {
		return nil, err
	}
	if v["rss_bytes"] == 0 || v["heap_alloc_bytes"] == 0 || v["fds"] == 0 || v["db_bytes"] == 0 || v["goroutines"] == 0 {
		return nil, fmt.Errorf("metrics incomplete")
	}
	v["unix_ns"] = uint64(time.Now().UnixNano())
	return v, nil
}
func cpuPct(before, after map[string]uint64) float64 {
	return 100 * float64(after["cpu_ns"]-before["cpu_ns"]) / float64(after["unix_ns"]-before["unix_ns"])
}

func guardDisk(ctx context.Context, cancel context.CancelCauseFunc) {
	for ctx.Err() == nil {
		var stat syscall.Statfs_t
		if err := syscall.Statfs(work, &stat); err != nil {
			cancel(err)
			return
		}
		if stat.Bavail*uint64(stat.Bsize) < 5_000_000_000 {
			cancel(fmt.Errorf("disk free space under 5 GB"))
			return
		}
		var size int64
		err := filepath.WalkDir(work, func(path string, d os.DirEntry, e error) error {
			if errors.Is(e, os.ErrNotExist) {
				return nil
			}
			if e != nil {
				return e
			}
			if d.Type().IsRegular() {
				st, e := d.Info()
				if errors.Is(e, os.ErrNotExist) {
					return nil
				}
				if e != nil {
					return e
				}
				size += st.Size()
			}
			return nil
		})
		if err != nil {
			cancel(err)
			return
		}
		if size > 2_700_000_000 {
			cancel(fmt.Errorf("file budget alert (>2.7 GB)"))
			return
		}
		pause(ctx, 2*time.Second)
	}
}

func startTarget() (func(context.Context) error, error) {
	l, err := net.Listen("tcp", "127.0.0.1:18000")
	if err != nil {
		return nil, err
	}
	go func() {
		for {
			c, e := l.Accept()
			if e != nil {
				return
			}
			go func() {
				defer c.Close()
				c.SetDeadline(time.Now().Add(3 * time.Second))
				buf := make([]byte, 1024)
				if _, e := io.ReadFull(c, buf); e == nil {
					_, _ = c.Write(buf)
				}
			}()
		}
	}()
	return func(ctx context.Context) error {
		for _, port := range []int{20096, 20097} { // two real clients, each with one TCP proxy.
			c, e := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", port))
			if e != nil {
				return e
			}
			c.SetDeadline(time.Now().Add(3 * time.Second))
			data := strings.Repeat("zfrp-load-bytes!", 64)
			if len(data) != 1024 {
				return fmt.Errorf("echo payload length mismatch: %d", len(data))
			}
			_, e = io.WriteString(c, data)
			buf := make([]byte, 1024)
			if e == nil {
				_, e = io.ReadFull(c, buf)
			}
			c.Close()
			if e != nil {
				return e
			}
			if string(buf) != data {
				return fmt.Errorf("real tunnel data mismatch")
			}
		}
		return nil
	}, nil
}

type retained struct {
	Hourly, Daily, Events, Audit                                               int64
	OldestHour, NewestHour, OldestEvent, NewestEvent, OldestAudit, NewestAudit int64
	OldestDay, NewestDay                                                       string
}

func retention(ctx context.Context, db *sql.DB) (r retained, err error) {
	err = db.QueryRowContext(ctx, `SELECT count(*),coalesce(min(bucket_at),0),coalesce(max(bucket_at),0) FROM traffic_hourly`).Scan(&r.Hourly, &r.OldestHour, &r.NewestHour)
	if err != nil {
		return
	}
	err = db.QueryRowContext(ctx, `SELECT count(*),coalesce(min(day),''),coalesce(max(day),'') FROM traffic_daily`).Scan(&r.Daily, &r.OldestDay, &r.NewestDay)
	if err != nil {
		return
	}
	err = db.QueryRowContext(ctx, `SELECT count(*),coalesce(min(occurred_at),0),coalesce(max(occurred_at),0) FROM node_events`).Scan(&r.Events, &r.OldestEvent, &r.NewestEvent)
	if err != nil {
		return
	}
	err = db.QueryRowContext(ctx, `SELECT count(*),coalesce(min(created_at),0),coalesce(max(created_at),0) FROM audit_logs`).Scan(&r.Audit, &r.OldestAudit, &r.NewestAudit)
	return
}

func soak(ctx context.Context, a *client, browserClients []*client, f fixture, duration time.Duration, out *panelOut, traffic func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := wait(ctx, 30*time.Second, "real TCP tunnels", func(ctx context.Context) bool { return traffic(ctx) == nil }); err != nil {
		return err
	}
	b, err := initBrowsers(ctx, browserClients, f.logInstance)
	if err != nil {
		return err
	}
	data, err := os.OpenFile(work+"/samples.jsonl", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer data.Close()
	db, err := database(true)
	if err != nil {
		return err
	}
	defer db.Close()
	initial, err := retention(ctx, db)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(data)
	mc := metricsClient()
	defer mc.CloseIdleConnections()
	var realOK, realErrors, httpErrors atomic.Uint64
	go func() {
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if traffic(ctx) == nil {
					realOK.Add(1)
				} else {
					realErrors.Add(1)
				}
			}
		}
	}()
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		cases := endpoints(f)
		for i := 0; ; i++ {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := a.do(ctx, "GET", cases[i%len(cases)].path, 200, nil, nil); err != nil {
					httpErrors.Add(1)
				}
			}
		}
	}()
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for round := 0; ; round++ {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				for i := 0; i < len(f.sims)/10; i++ {
					f.sims[(round*11+i)%len(f.sims)].disconnect.Store(time.Now().Add(5 * time.Second).UnixNano())
				}
			}
		}
	}()
	busyBefore := out.busy.Load()
	start := time.Now()
	timer := time.NewTimer(duration)
	defer timer.Stop()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	var prev map[string]uint64
	var records []map[string]uint64
	var logSamples []logHealth
	sample := func() error {
		m, err := snapshot(ctx, mc)
		if err != nil {
			return err
		}
		m["sqlite_busy_log_lines"] = out.busy.Load()
		m["real_tcp_pair_successes"] = realOK.Load()
		m["real_tcp_pair_errors"] = realErrors.Load()
		m["http_errors"] = httpErrors.Load()
		now := time.Now()
		logSamples = make([]logHealth, len(b.logs))
		for i := range b.logs {
			logSamples[i] = b.logs[i].snapshot(now, i+1)
			if logSamples[i].Online {
				m["browser_active"]++
			}
		}
		row := obj{"elapsed_s": now.Sub(start).Seconds(), "metrics": m, "log_subscriptions": logSamples}
		if prev != nil {
			row["cpu_pct_single_core"] = cpuPct(prev, m)
		}
		prev = m
		if now.Sub(start) >= time.Hour {
			records = append(records, m)
		}
		if err = enc.Encode(row); err != nil {
			return err
		}
		return data.Sync()
	}
	if err = sample(); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err = sample(); err != nil {
				return err
			}
		case <-timer.C:
			if err = sample(); err != nil {
				return err
			}
			final, err := retention(ctx, db)
			if err != nil {
				return err
			}
			report := obj{"seconds": time.Since(start).Seconds(), "real_tcp_pair_successes": realOK.Load(), "real_tcp_pair_errors": realErrors.Load(), "http_errors": httpErrors.Load(), "browser_log_events": b.chunks.Load(), "before": initial, "after": final, "sqlite_busy_log_lines": out.busy.Load(), "sqlite_busy_offline_seed_log_lines": f.seedBusy, "sqlite_busy_during_samples_log_lines": out.busy.Load() - busyBefore}
			report["log_subscriptions"] = logSamples
			reasons := logHealthFailures(logSamples)
			if realOK.Load() == 0 || realErrors.Load() > 0 || httpErrors.Load() > 0 {
				reasons = append(reasons, "real or simulated workload did not remain healthy")
			}
			now := time.Now().UTC()
			if duration >= 2*time.Hour && (final.OldestHour < now.Add(-91*24*time.Hour).UnixMilli() || final.OldestEvent < now.Add(-31*24*time.Hour).UnixMilli() || final.OldestAudit < now.Add(-91*24*time.Hour).UnixMilli() || final.OldestDay < now.AddDate(0, 0, -366).Format(time.DateOnly) || final.Hourly > (90*24+24)*int64(len(f.tunnels)) || final.Daily > 366*int64(len(f.tunnels))) {
				reasons = append(reasons, "retention age or logical row budget exceeded")
			}
			if duration < 24*time.Hour {
				report["verdict"] = "short_run_only"
			} else {
				trend := map[string]bool{}
				for key, tolerance := range map[string]uint64{"rss_bytes": 8 << 20, "live_heap_bytes": 4 << 20, "goroutines": 5, "fds": 5} {
					trend[key] = sustainedGrowth(records, key, tolerance)
					if trend[key] {
						reasons = append(reasons, "growth or insufficient post-warmup samples: "+key)
					}
				}
				report["sustained_growth"] = trend
				report["verdict"] = "pass"
			}
			if len(reasons) > 0 {
				report["verdict"] = "fail"
				report["reasons"] = reasons
			}
			if err = writeJSON("soak.json", report); err != nil {
				return err
			}
			if len(reasons) > 0 {
				return fmt.Errorf("%s", strings.Join(reasons, "; "))
			}
			return nil
		}
	}
}

// A plateau does not excuse earlier growth. Compare the first and final
// sixth of the post-warmup samples using medians to suppress transient peaks.
func sustainedGrowth(rows []map[string]uint64, key string, tolerance uint64) bool {
	if len(rows) < 1311 {
		return true
	} // At least 95% of the 23-hour minute samples.
	n := len(rows) / 6
	values := make([]uint64, n)
	median := func(window []map[string]uint64) uint64 {
		for i, r := range window {
			values[i] = r[key]
		}
		slices.Sort(values)
		return values[n/2]
	}
	first, last := median(rows[:n]), median(rows[len(rows)-n:])
	return last > first && last-first > tolerance
}
