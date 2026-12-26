package alert

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/node"
)

func queueTestEvent(t *testing.T, m *Module, rule, key, message string, at time.Time) {
	t.Helper()
	exec(t, m, `INSERT INTO alert_events(id,rule_id,rule_type,target_type,target_id,status,message,fired_at) VALUES(?,?,'deploy_failed','instance',?,'firing',?,?)`, key, rule, key, message, at.UnixMilli())
	if err := enqueue(t.Context(), m.DB, rule, key, "firing", at.UnixMilli()); err != nil {
		t.Fatal(err)
	}
}
func mustClaimAt(t *testing.T, m *Module, at time.Time) job {
	t.Helper()
	j, err := m.claimAt(t.Context(), at)
	if err != nil || j.key == "" {
		t.Fatalf("expected queued notification: %v", err)
	}
	return j
}
func processTestJob(t *testing.T, m *Module, j job, at time.Time) *deliveryError {
	t.Helper()
	r := m.deliver(t.Context(), j)
	if err := m.finish(t.Context(), j, at, r); err != nil {
		t.Fatal(err)
	}
	return r
}

func webhookFixture(t *testing.T, m *Module, handler http.HandlerFunc) string {
	t.Helper()
	s := httptest.NewServer(handler)
	t.Cleanup(s.Close)
	m.sender.webhook.Transport = &http.Transport{DialContext: guardedDial(func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}, func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, s.Listener.Addr().String())
	}, nil)}
	c, _ := create(t, m.createChannel, `{"name":"fixture","type":"webhook","webhook":{"url":"http://mock.example/"}}`)
	return c
}

func Test403OutageKeepsAgedBacklogAsDigests(t *testing.T) {
	m := fixture(t)
	ctx := t.Context()
	var healthy atomic.Bool
	var digests, singles, objects atomic.Int32
	c := webhookFixture(t, m, func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			w.WriteHeader(403)
			return
		}
		var n notification
		_ = json.NewDecoder(r.Body).Decode(&n)
		if n.Kind == "digest" {
			digests.Add(1)
			objects.Add(int32(len(n.Targets)))
		} else {
			singles.Add(1)
		}
		w.WriteHeader(204)
	})
	r, _ := create(t, m.createRule, `{"name":"aged","type":"deploy_failed","channel_ids":["`+c+`"]}`)
	now := time.Now().Truncate(time.Millisecond)
	for i := range 300 {
		key := fmt.Sprintf("old-%03d", i)
		queueTestEvent(t, m, r, key, key, now.Add(-25*time.Hour))
	}
	for step := range 120 {
		at := now.Add(time.Duration(step) * time.Minute)
		j, err := m.claimAt(ctx, at)
		if err != nil {
			t.Fatal(err)
		}
		if j.key != "" {
			if got := processTestJob(t, m, j, at); got == nil || got.class != deliveryConfig {
				t.Fatalf("expected 403: %v", got)
			}
		}
	}
	healthy.Store(true)
	at := now.Add(8 * time.Hour)
	for range 2 {
		if got := processTestJob(t, m, mustClaimAt(t, m, at), at); got != nil {
			t.Fatal(got)
		}
	}
	if digests.Load() != 2 || singles.Load() != 0 || objects.Load() != 300 {
		t.Fatalf("403 outage lost digests: summaries=%d singles=%d objects=%d", digests.Load(), singles.Load(), objects.Load())
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='sent' AND force_single=0`, 300)
}

func TestRefusedDigestSplitsAndPacesSingles(t *testing.T) {
	m := fixture(t)
	ctx := t.Context()
	var digests, singles atomic.Int32
	c := webhookFixture(t, m, func(w http.ResponseWriter, r *http.Request) {
		var n notification
		_ = json.NewDecoder(r.Body).Decode(&n)
		if n.Kind == "digest" {
			digests.Add(1)
			w.WriteHeader(400)
			return
		}
		singles.Add(1)
		w.WriteHeader(204)
	})
	r, _ := create(t, m.createRule, `{"name":"split","type":"deploy_failed","channel_ids":["`+c+`"]}`)
	now := time.Now().Truncate(time.Millisecond)
	for _, key := range []string{"one", "two", "three"} {
		queueTestEvent(t, m, r, key, key, now.Add(-25*time.Hour))
	}
	if got := processTestJob(t, m, mustClaimAt(t, m, now), now); got == nil || got.class != deliveryMessage {
		t.Fatal("digest content rejection not recognized", got)
	}
	at := now.Add(channelProbeInterval)
	for i := range 3 {
		j := mustClaimAt(t, m, at)
		if len(j.rows) != 1 || j.payload.Kind != "firing" {
			t.Fatal("rejected digest was not split into individual alerts")
		}
		if got := processTestJob(t, m, j, at); got != nil {
			t.Fatal(got)
		}
		if i < 2 {
			if got, err := m.claimAt(ctx, at.Add(splitInterval-time.Millisecond)); err != nil || got.key != "" {
				t.Fatal("split sends were not paced", err)
			}
		}
		at = at.Add(splitInterval)
	}
	if digests.Load() != 1 || singles.Load() != 3 {
		t.Fatal("wrong number of split or digest sends")
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='sent'`, 3)
}

func TestThreeFaultsAndPeerSuccessesDoNotDiscard(t *testing.T) {
	m := fixture(t)
	var healthy atomic.Bool
	c := webhookFixture(t, m, func(w http.ResponseWriter, _ *http.Request) {
		if healthy.Load() {
			w.WriteHeader(204)
		} else {
			w.WriteHeader(403)
		}
	})
	k, _ := create(t, m.createRule, `{"name":"flap","type":"deploy_failed","channel_ids":["`+c+`"]}`)
	now := time.Now().Truncate(time.Millisecond)
	queueTestEvent(t, m, k, "original", "valid", now)
	for i, minute := range []int{0, 15, 45} {
		at := now.Add(time.Duration(minute) * time.Minute)
		healthy.Store(false)
		j := mustClaimAt(t, m, at)
		if j.rows[0].eventID != "original" {
			t.Fatal("wrong retried alert")
		}
		if got := processTestJob(t, m, j, at); got == nil || got.class != deliveryConfig {
			t.Fatal("expected 403", got)
		}
		peer := fmt.Sprintf("peer-%d", i)
		probe := at.Add(15 * time.Minute)
		queueTestEvent(t, m, k, peer, "good", probe)
		healthy.Store(true)
		if got := processTestJob(t, m, mustClaimAt(t, m, probe), probe); got != nil {
			t.Fatal(got)
		}
	}
	var status string
	if err := m.DB.QueryRowContext(t.Context(), `SELECT status FROM alert_deliveries WHERE event_id='original'`).Scan(&status); err != nil || status != "pending" {
		t.Fatalf("normal notification discarded after three interruptions: %s %v", status, err)
	}
	at := now.Add(105 * time.Minute)
	if got := processTestJob(t, m, mustClaimAt(t, m, at), at); got != nil {
		t.Fatal(got)
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='sent'`, 4)
}

func TestReserveNewestFreshAndRetryLanesAcrossRestart(t *testing.T) {
	for _, bad := range []int{1, 10} {
		t.Run(strconv.Itoa(bad), func(t *testing.T) {
			m := fixture(t)
			ctx := t.Context()
			c := webhookFixture(t, m, func(w http.ResponseWriter, r *http.Request) {
				var n notification
				_ = json.NewDecoder(r.Body).Decode(&n)
				if strings.HasPrefix(n.TargetID, "bad") {
					w.WriteHeader(403)
					return
				}
				w.WriteHeader(204)
			})
			k, _ := create(t, m.createRule, `{"name":"fair","type":"deploy_failed","channel_ids":["`+c+`"]}`)
			now := time.Now().Truncate(time.Millisecond)
			for i := range bad {
				key := fmt.Sprintf("bad-%02d", i)
				queueTestEvent(t, m, k, key, key, now)
			}
			if got := processTestJob(t, m, mustClaimAt(t, m, now), now); got == nil {
				t.Fatal("expected initial rejection")
			}
			sender := m.sender
			m = New(m.Deps)
			m.sender = sender
			queueTestEvent(t, m, k, "new", "good", now.Add(time.Second))
			at := now.Add(time.Minute)
			if j, err := m.claimAt(ctx, at.Add(-time.Millisecond)); err != nil || j.key != "" {
				t.Fatal("fresh lane ignored persisted gate", err)
			}
			j := mustClaimAt(t, m, at)
			if j.rows[0].eventID != "new" {
				t.Fatalf("fresh alert was blocked by older poison: %s", j.rows[0].eventID)
			}
			if got := processTestJob(t, m, j, at); got != nil {
				t.Fatal(got)
			}
			count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='failed'`, 0)
		})
	}
}

func TestDaysOfOutageWithBriefRecoveryEventuallyDeliverOnce(t *testing.T) {
	m := fixture(t)
	ctx := t.Context()
	var healthy atomic.Bool
	var mu sync.Mutex
	delivered := map[string]int{}
	c := webhookFixture(t, m, func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			w.WriteHeader(403)
			return
		}
		var n notification
		_ = json.NewDecoder(r.Body).Decode(&n)
		mu.Lock()
		defer mu.Unlock()
		if len(n.Targets) == 0 {
			delivered[n.TargetID]++
		}
		for _, t := range n.Targets {
			delivered[t.ID]++
		}
		w.WriteHeader(204)
	})
	k, _ := create(t, m.createRule, `{"name":"days","type":"deploy_failed","channel_ids":["`+c+`"]}`)
	now := time.Now().Truncate(time.Millisecond)
	for i := range 25 {
		key := fmt.Sprintf("nd-%d", i)
		queueTestEvent(t, m, k, key, key, now)
	}
	sender := m.sender
	for min := 0; min < 3*24*60; min += 5 {
		at := now.Add(time.Duration(min) * time.Minute)
		healthy.Store(min > 0 && min%360 == 0)
		if min == 24*60 {
			m = New(m.Deps)
			m.sender = sender
		}
		j, err := m.claimAt(ctx, at)
		if err != nil {
			t.Fatal(err)
		}
		if j.key != "" {
			processTestJob(t, m, j, at)
		}
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='failed'`, 0)
	healthy.Store(true)
	at := now.Add(4 * 24 * time.Hour)
	for range 25 {
		j, err := m.claimAt(ctx, at)
		if err != nil {
			t.Fatal(err)
		}
		if j.key == "" {
			break
		}
		if got := processTestJob(t, m, j, at); got != nil {
			t.Fatal(got)
		}
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='sent'`, 25)
	mu.Lock()
	defer mu.Unlock()
	if len(delivered) != 25 {
		t.Fatal("outage lost notifications")
	}
	for id, n := range delivered {
		if n != 1 {
			t.Fatalf("duplicate %s: %d", id, n)
		}
	}
}

// A small implicit-TLS SMTP service for exercising envelope recipients and
// deciding on DATA responses; only loopback inside the test container.
func simpleMailFixture(t *testing.T, m *Module, users []string, rcpt func(string) bool, data func([]string, string) string, rejectedReply ...func() string) string {
	t.Helper()
	tlsHTTP := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(tlsHTTP.Close)
	roots := x509.NewCertPool()
	roots.AddCert(tlsHTTP.Certificate())
	m.sender.smtpDial = (&net.Dialer{}).DialContext // local SMTP fixture only
	m.sender.smtpTLS = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { listener.Close(); <-done })
	go func() {
		defer close(done)
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			func() {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				wire := tls.Server(c, &tls.Config{Certificates: tlsHTTP.TLS.Certificates})
				rd := bufio.NewReader(wire)
				fmt.Fprint(wire, "220 fixture ESMTP\r\n")
				var accepted []string
				for {
					line, err := rd.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimSpace(line)
					switch {
					case strings.HasPrefix(line, "RCPT TO:"):
						addr := strings.TrimPrefix(line, "RCPT TO:")
						addr = strings.Trim(addr, "<>")
						if rcpt != nil && !rcpt(addr) {
							reply := "450 retry later"
							if len(rejectedReply) > 0 {
								reply = rejectedReply[0]()
							}
							fmt.Fprint(wire, reply+"\r\n")
							continue
						}
						accepted = append(accepted, addr)
					case line == "DATA":
						fmt.Fprint(wire, "354 data\r\n")
						var msg strings.Builder
						for {
							line, err := rd.ReadString('\n')
							if err != nil {
								return
							}
							if line == ".\r\n" {
								break
							}
							msg.WriteString(line)
						}
						_, body, _ := strings.Cut(msg.String(), "\r\n\r\n")
						decoded, _ := io.ReadAll(base64.NewDecoder(base64.StdEncoding, strings.NewReader(body)))
						fmt.Fprint(wire, data(accepted, string(decoded))+"\r\n")
						accepted = nil
						continue
					}
					fmt.Fprint(wire, "250 ok\r\n")
				}
			}()
		}
	}()
	addresses := make([]string, len(users))
	for i, u := range users {
		addresses[i] = u + "@example.com"
	}
	to, _ := json.Marshal(addresses)
	c, _ := create(t, m.createChannel, `{"name":"mail","type":"email","email":{"host":"127.0.0.1","port":`+strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)+`,"security":"tls","from":"from@example.com","to":`+string(to)+`}}`)
	return c
}

func TestSMTPRecoveryReachesAcceptedRecipients(t *testing.T) {
	for _, during := range []bool{false, true} {
		t.Run(fmt.Sprintf("during_send=%v", during), func(t *testing.T) {
			m := fixture(t)
			ctx := t.Context()
			nodes := &fakeNodes{now: []node.Node{{ID: "nod_1"}}}
			m.Nodes = nodes
			now := time.Now().Truncate(time.Millisecond)
			firingAt := now.Add(batchWindow)
			recoverAt := firingAt.Add(time.Second)
			recoverNode := func() error { nodes.now[0].Online = true; return m.reconcile(ctx, recoverAt) }
			var allowGrey atomic.Bool
			var mu sync.Mutex
			messages := map[string][]string{}
			var hookErr error
			c := simpleMailFixture(t, m, []string{"normal", "grey"}, func(addr string) bool { return !strings.HasPrefix(addr, "grey@") || allowGrey.Load() }, func(addresses []string, text string) string {
				mu.Lock()
				defer mu.Unlock()
				if during && len(messages) == 0 {
					hookErr = recoverNode()
				}
				for _, addr := range addresses {
					messages[addr] = append(messages[addr], text)
				}
				return "250 accepted"
			})
			create(t, m.createRule, `{"name":"nodes","type":"node_offline","channel_ids":["`+c+`"]}`)
			if err := m.reconcile(ctx, now); err != nil {
				t.Fatal(err)
			}
			got := processTestJob(t, m, mustClaimAt(t, m, firingAt), firingAt.Add(2*time.Second))
			if got == nil || got.class != deliveryPartialRetry {
				t.Fatalf("expected partial accepted firing, got %v", got)
			}
			mu.Lock()
			err := hookErr
			mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			if !during {
				if err := recoverNode(); err != nil {
					t.Fatal(err)
				}
			}
			call(t, m.updateChannel, c, `{"email":{"from":"new-sender@example.com","to":["grey@example.com","normal@example.com"]}}`, 200)
			at := firingAt.Add(7 * time.Second)
			j := mustClaimAt(t, m, at)
			if j.payload.Kind != "resolved" || !slices.Equal(j.payload.recipients, []int{0}) {
				t.Fatalf("recovery to accepted recipients was blocked: kind=%s subset=%v", j.payload.Kind, j.payload.recipients)
			}
			if got := processTestJob(t, m, j, at); got != nil {
				t.Fatal(got)
			}
			allowGrey.Store(true)
			j = mustClaimAt(t, m, at)
			if j.payload.Kind != "firing" || !slices.Equal(j.payload.recipients, []int{1}) {
				t.Fatalf("unexpected retry kind=%s subset=%v", j.payload.Kind, j.payload.recipients)
			}
			if got := processTestJob(t, m, j, at); got != nil {
				t.Fatal(got)
			}
			mu.Lock()
			defer mu.Unlock()
			a, b := messages["normal@example.com"], messages["grey@example.com"]
			if len(a) != 2 || strings.Contains(a[0], "恢复") || !strings.HasPrefix(a[1], "已恢复：") || len(b) != 1 || !strings.Contains(b[0], "现已恢复") {
				t.Fatalf("wrong deliveries: %v", messages)
			}
			count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='sent'`, 2)
		})
	}
}

func TestClaimRechecksTimeAfterConcurrentWriter(t *testing.T) {
	for _, gate := range []string{"lease", "rate", "probe", "fresh", "split"} {
		t.Run(gate, func(t *testing.T) {
			m := fixture(t)
			ctx := t.Context()
			c, _ := create(t, m.createChannel, `{"name":"hook","type":"webhook","webhook":{"url":"https://example.com/"}}`)
			r, _ := create(t, m.createRule, `{"name":"gate","type":"deploy_failed","channel_ids":["`+c+`"]}`)
			base := time.Now().Truncate(time.Millisecond)
			later := base.Add(time.Second)
			queueTestEvent(t, m, r, "waiting", "ready", base)
			writer, err := m.DB.BeginTx(ctx, &sql.TxOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Rollback()
			sampled := make(chan struct{})
			type answer struct {
				j   job
				err error
			}
			done := make(chan answer, 1)
			go func() {
				calls := 0
				j, err := m.claimWithClock(ctx, func() time.Time {
					calls++
					if calls == 1 {
						close(sampled)
						return base
					}
					return later
				})
				done <- answer{j, err}
			}()
			<-sampled
			switch gate {
			case "lease":
				_, err = writer.ExecContext(ctx, `UPDATE alert_deliveries SET lease_until=?,lease_id='other-worker'`, later.Add(deliveryLease).UnixMilli())
			case "rate":
				_, err = writer.ExecContext(ctx, `UPDATE alert_channels SET pause_until=?,pause_started_at=?`, later.Add(deliveryHorizon).UnixMilli(), later.UnixMilli())
			case "probe":
				_, err = writer.ExecContext(ctx, `UPDATE alert_channels SET config_blocked=1,probe_until=?,probe_started_at=?`, later.Add(channelProbeInterval).UnixMilli(), later.UnixMilli())
				if err == nil {
					_, err = writer.ExecContext(ctx, `UPDATE alert_deliveries SET attempts=1`)
				}
			case "fresh":
				_, err = writer.ExecContext(ctx, `UPDATE alert_channels SET config_blocked=1,fresh_until=?`, later.Add(channelFreshInterval).UnixMilli())
			case "split":
				_, err = writer.ExecContext(ctx, `UPDATE alert_channels SET split_until=?`, later.Add(splitInterval).UnixMilli())
				if err == nil {
					_, err = writer.ExecContext(ctx, `UPDATE alert_deliveries SET force_single=1`)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := writer.Commit(); err != nil {
				t.Fatal(err)
			}
			got := <-done
			if got.err != nil || got.j.key != "" {
				t.Fatalf("concurrent writer's %s gate bypassed: %s %v", gate, got.j.key, got.err)
			}
		})
	}
}

func TestPendingRetentionExpiresAndRecordsChannelDiagnostic(t *testing.T) {
	m := fixture(t)
	m.Settings = fakeSettings{days: 1}
	ctx := t.Context()
	c, _ := create(t, m.createChannel, `{"name":"hook","type":"webhook","webhook":{"url":"https://example.com/"}}`)
	r, _ := create(t, m.createRule, `{"name":"retention","type":"deploy_failed","channel_ids":["`+c+`"]}`)
	now := time.Now().Truncate(time.Millisecond)
	for _, key := range []string{"old1", "old2", "active"} {
		queueTestEvent(t, m, r, key, key, now.Add(-49*time.Hour))
	}
	for i := range 200 {
		key := fmt.Sprintf("old-bulk-%03d", i)
		queueTestEvent(t, m, r, key, key, now.Add(-49*time.Hour))
	}
	queueTestEvent(t, m, r, "recent", "recent", now)
	queueTestEvent(t, m, r, "digest-window", "digest-window", now.Add(-25*time.Hour))
	exec(t, m, `UPDATE alert_deliveries SET lease_id='active-worker',lease_until=? WHERE event_id='active'`, now.Add(deliveryLease).UnixMilli())
	if err := m.prune(ctx, now); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := m.DB.QueryRowContext(ctx, `SELECT count(*) FROM alert_deliveries WHERE status='failed'`).Scan(&n); err != nil || n != 202 {
		t.Fatalf("retention did not expire only unleased old deliveries: %d %v", n, err)
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='pending'`, 3)
	if body := call(t, m.listChannels, "", "", 200); !strings.Contains(body, "作废 202 条") {
		t.Fatal("retention dropped the channel diagnostic")
	}
}

func TestSplitSMTPDigestKeepsAcceptedRecipientsAndAvoidsDuplicateRecovery(t *testing.T) {
	m := fixture(t)
	ctx := t.Context()
	var phase atomic.Int32
	var mu sync.Mutex
	counts := map[string]int{}
	c := simpleMailFixture(t, m, []string{"normal", "grey"}, func(addr string) bool { return !strings.HasPrefix(addr, "grey@") || phase.Load() != 0 }, func(addrs []string, text string) string {
		if phase.Load() == 1 && strings.Contains(text, "摘要") {
			return "550 5.6.0 message content rejected"
		}
		mu.Lock()
		defer mu.Unlock()
		for _, addr := range addrs {
			counts[addr]++
		}
		return "250 accepted"
	})
	r, _ := create(t, m.createRule, `{"name":"smtp","type":"deploy_failed","channel_ids":["`+c+`"]}`)
	now := time.Now().Truncate(time.Millisecond)
	for _, key := range []string{"old-a", "old-b"} {
		queueTestEvent(t, m, r, key, key, now.Add(-25*time.Hour))
		exec(t, m, `UPDATE alert_events SET status='resolved',resolved_at=? WHERE id=?`, now.UnixMilli(), key)
		if err := enqueue(ctx, m.DB, r, key, "resolved", now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	if got := processTestJob(t, m, mustClaimAt(t, m, now), now); got == nil || got.class != deliveryPartialRetry {
		t.Fatal("expected partial acceptance of combined firing", got)
	}
	// Already accepted combined-firing recipients must never get a separate
	// recovery, even if later retries fail or the original is retired.
	var n int
	if err := m.DB.QueryRowContext(ctx, `SELECT count(*) FROM alert_deliveries WHERE kind='resolved' AND status='pending'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("combined partial acceptance left duplicate recovery placeholders: %d %v", n, err)
	}
	phase.Store(1)
	at := now.Add(5 * time.Second)
	if got := processTestJob(t, m, mustClaimAt(t, m, at), at); got == nil || got.class != deliveryMessage {
		t.Fatal("expected retry digest rejection", got)
	}
	phase.Store(2)
	at = at.Add(30 * time.Minute)
	for range 2 {
		j := mustClaimAt(t, m, at)
		if len(j.rows) != 1 || !slices.Equal(j.payload.recipients, []int{1}) || j.payload.Kind != "firing" {
			t.Fatalf("split lost pending SMTP selection or regrouped: %s %v", j.payload.Kind, j.payload.recipients)
		}
		if got := processTestJob(t, m, j, at); got != nil {
			t.Fatal(got)
		}
		at = at.Add(splitInterval)
	}
	mu.Lock()
	defer mu.Unlock()
	if counts["normal@example.com"] != 1 || counts["grey@example.com"] != 2 {
		t.Fatalf("split repeated accepted recipients: %v", counts)
	}
}

func TestRefusedOrdinaryBatchAlsoSplits(t *testing.T) {
	m := fixture(t)
	ctx := t.Context()
	c := webhookFixture(t, m, func(w http.ResponseWriter, r *http.Request) {
		var n notification
		_ = json.NewDecoder(r.Body).Decode(&n)
		if len(n.Targets) > 1 {
			w.WriteHeader(422)
			return
		}
		w.WriteHeader(204)
	})
	r, _ := create(t, m.createRule, `{"name":"nodes","type":"node_offline","channel_ids":["`+c+`"]}`)
	now := time.Now().Truncate(time.Millisecond)
	for _, key := range []string{"nod_first", "nod_second"} {
		exec(t, m, `INSERT INTO alert_events(id,rule_id,rule_type,target_type,target_id,status,message,fired_at) VALUES(?,?,'node_offline','node',?,'firing','offline',?)`, key, r, key, now.Add(-batchWindow).UnixMilli())
		if err := enqueue(ctx, m.DB, r, key, "firing", now.Add(-batchWindow).UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	first := mustClaimAt(t, m, now)
	if len(first.rows) != 2 || first.digested {
		t.Fatal("fixture did not send an ordinary batch")
	}
	if got := processTestJob(t, m, first, now); got == nil || got.class != deliveryMessage {
		t.Fatal("fixture did not reject the batch payload", got)
	}
	at := now.Add(channelProbeInterval)
	for range 2 {
		j, err := m.claimAt(ctx, at)
		if err != nil || len(j.rows) != 1 || j.digested {
			t.Fatalf("rejected ordinary batch was not split: %v", err)
		}
		if got := processTestJob(t, m, j, at); got != nil {
			t.Fatal(got)
		}
		at = at.Add(splitInterval)
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='sent'`, 2)
}

func TestSMTPRecipientQuotaKeepsUnsentSubset(t *testing.T) {
	m := fixture(t)
	var phase atomic.Int32
	var mu sync.Mutex
	seen := map[string]int{}
	c := simpleMailFixture(t, m, []string{"normal", "grey"}, func(addr string) bool {
		return phase.Load() == 2 || phase.Load() == 0 && strings.HasPrefix(addr, "normal@")
	}, func(addrs []string, _ string) string {
		mu.Lock()
		defer mu.Unlock()
		for _, a := range addrs {
			seen[a]++
		}
		return "250 accepted"
	}, func() string {
		if phase.Load() == 1 {
			return "550 5.4.5 daily quota exceeded"
		}
		return "450 temporarily unavailable"
	})
	k, _ := create(t, m.createRule, `{"name":"quota","type":"deploy_failed","channel_ids":["`+c+`"]}`)
	now := time.Now().Truncate(time.Millisecond)
	queueTestEvent(t, m, k, "quota", "valid", now)
	if got := processTestJob(t, m, mustClaimAt(t, m, now), now); got == nil || got.class != deliveryPartialRetry {
		t.Fatal("expected partial delivery", got)
	}
	phase.Store(1)
	at := now.Add(5 * time.Second)
	if got := processTestJob(t, m, mustClaimAt(t, m, at), at); got == nil || got.class != deliveryConfig {
		t.Fatalf("SMTP quota at RCPT was not a channel refusal: %v", got)
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='pending' AND smtp_remaining='[1]'`, 1)
	phase.Store(2)
	at = now.Add(5 * time.Hour)
	if got := processTestJob(t, m, mustClaimAt(t, m, at), at); got != nil {
		t.Fatal(got)
	}
	mu.Lock()
	defer mu.Unlock()
	if seen["normal@example.com"] != 1 || seen["grey@example.com"] != 1 {
		t.Fatalf("quota retry duplicated or lost a recipient: %v", seen)
	}
}

func TestBackoffAndSevenDayRetentionCap(t *testing.T) {
	m := fixture(t)
	m.Settings = fakeSettings{days: 30}
	ctx := t.Context()
	c := webhookFixture(t, m, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(403) })
	k, _ := create(t, m.createRule, `{"name":"cap","type":"deploy_failed","channel_ids":["`+c+`"]}`)
	now := time.Now().Truncate(time.Millisecond)
	queueTestEvent(t, m, k, "refused", "valid", now)
	at := now
	for _, delay := range []time.Duration{15 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour, 4 * time.Hour, 6 * time.Hour, 6 * time.Hour} {
		j := mustClaimAt(t, m, at)
		if got := processTestJob(t, m, j, at); got == nil || got.class != deliveryConfig {
			t.Fatal("expected refusal", got)
		}
		at = at.Add(delay)
		var planned int64
		if err := m.DB.QueryRowContext(ctx, `SELECT next_attempt_at FROM alert_deliveries WHERE event_id='refused'`).Scan(&planned); err != nil || planned != at.UnixMilli() {
			t.Fatalf("unexpected refusal backoff: next=%d want=%d err=%v", planned, at.UnixMilli(), err)
		}
	}
	if err := m.prune(ctx, now.Add(7*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='pending'`, 1)
	if err := m.prune(ctx, now.Add(7*24*time.Hour+time.Second)); err != nil {
		t.Fatal(err)
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='failed'`, 1)
}

func TestDegradedRetryGateDoesNotConsumeFreshLane(t *testing.T) {
	m := fixture(t)
	ctx := t.Context()
	c := webhookFixture(t, m, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(403) })
	k, _ := create(t, m.createRule, `{"name":"lanes","type":"deploy_failed","channel_ids":["`+c+`"]}`)
	now := time.Now().Truncate(time.Millisecond)
	queueTestEvent(t, m, k, "tried-many", "valid", now.Add(-time.Minute))
	queueTestEvent(t, m, k, "tried-once", "valid", now)
	exec(t, m, `UPDATE alert_channels SET config_blocked=1 WHERE id=?`, c)
	exec(t, m, `UPDATE alert_deliveries SET attempts=CASE event_id WHEN 'tried-many' THEN 3 ELSE 1 END`)
	j := mustClaimAt(t, m, now)
	if j.rows[0].eventID != "tried-once" {
		t.Fatal("retry lane did not prefer fewest attempts")
	}
	processTestJob(t, m, j, now)
	queueTestEvent(t, m, k, "fresh-old", "valid", now.Add(time.Second))
	queueTestEvent(t, m, k, "fresh-new", "valid", now.Add(2*time.Second))
	at := now.Add(2 * time.Second)
	j = mustClaimAt(t, m, at)
	if j.rows[0].eventID != "fresh-new" {
		t.Fatal("fresh lane picked an older alert")
	}
	processTestJob(t, m, j, at)
	if j, err := m.claimAt(ctx, at.Add(time.Minute-time.Millisecond)); err != nil || j.key != "" {
		t.Fatal("fresh lane sent more than one notification a minute", err)
	}
	at = at.Add(time.Minute)
	j = mustClaimAt(t, m, at)
	if j.rows[0].eventID != "fresh-old" {
		t.Fatal("retry gate interfered with fresh lane")
	}
	processTestJob(t, m, j, at)
	if j, err := m.claimAt(ctx, now.Add(15*time.Minute-time.Millisecond)); err != nil || j.key != "" {
		t.Fatal("retry lane sent more than once in fifteen minutes", err)
	}
	j = mustClaimAt(t, m, now.Add(15*time.Minute))
	if j.rows[0].eventID != "tried-many" {
		t.Fatal("retry gate was reset by fresh failure")
	}
}
