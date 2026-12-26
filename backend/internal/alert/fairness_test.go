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

func TestRefusedDigestSplitsIntoIndividualAlerts(t *testing.T) {
	m := fixture(t)
	var digests atomic.Int32
	c := webhookFixture(t, m, func(w http.ResponseWriter, r *http.Request) {
		var n notification
		_ = json.NewDecoder(r.Body).Decode(&n)
		if n.Kind == "digest" {
			digests.Add(1)
			w.WriteHeader(400)
			return
		}
		w.WriteHeader(204)
	})
	r, _ := create(t, m.createRule, `{"name":"fair","type":"deploy_failed","channel_ids":["`+c+`"]}`)
	now := time.Now().Truncate(time.Millisecond)
	for _, key := range []string{"old-a", "old-b"} {
		queueTestEvent(t, m, r, key, key, now.Add(-25*time.Hour))
	}
	if got := processTestJob(t, m, mustClaimAt(t, m, now), now); got == nil || got.class != deliveryConfig {
		t.Fatal("expected rejected digest", got)
	}
	queueTestEvent(t, m, r, "fresh", "good", now.Add(time.Second))
	at := now.Add(channelProbeInterval)
	if j, err := m.claimAt(t.Context(), at.Add(-time.Second)); err != nil || j.key != "" {
		t.Fatal("digest bypassed channel probe limit", err)
	}
	for i := range 3 {
		j := mustClaimAt(t, m, at)
		if i == 0 && j.rows[0].eventID != "fresh" {
			t.Fatal("digest starved the fresh notification")
		}
		if len(j.rows) != 1 || j.payload.Kind != "firing" {
			t.Fatal("rejected digest was not split into individual alerts")
		}
		if got := processTestJob(t, m, j, at); got != nil {
			t.Fatal(got)
		}
	}
	if digests.Load() != 1 {
		t.Fatal("digest was retried as a digest")
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='sent'`, 3)
}

func TestPoisonedSMTPMessageRequiresThreeConfirmedRounds(t *testing.T) {
	m := fixture(t)
	ctx := t.Context()
	c := simpleMailFixture(t, m, []string{"normal"}, nil, func(_ []string, text string) string {
		if strings.Contains(text, "refused-body") {
			return "550 5.7.1 policy denied"
		}
		return "250 accepted"
	})
	r, _ := create(t, m.createRule, `{"name":"fair","type":"deploy_failed","channel_ids":["`+c+`"]}`)
	now := time.Now().Truncate(time.Millisecond)
	queueTestEvent(t, m, r, "refused", "refused-body", now)
	at := now
	for i := range 3 {
		j := mustClaimAt(t, m, at)
		if j.rows[0].eventID != "refused" {
			t.Fatal("not the poisoned payload", j.rows[0].eventID)
		}
		if got := processTestJob(t, m, j, at); got == nil || got.class != deliveryConfig {
			t.Fatalf("expected config-class rejection: %v", got)
		}
		var rounds int
		var status string
		var planned int64
		if err := m.DB.QueryRowContext(ctx, `SELECT refusal_rounds,status,next_attempt_at FROM alert_deliveries WHERE event_id='refused'`).Scan(&rounds, &status, &planned); err != nil || rounds != i || status != "pending" {
			t.Fatalf("refusal was counted without a later peer success: rounds=%d status=%s err=%v", rounds, status, err)
		}
		var baseline int64
		if err := m.DB.QueryRowContext(ctx, `SELECT refusal_success_count FROM alert_deliveries WHERE event_id='refused'`).Scan(&baseline); err != nil || baseline != int64(i) {
			t.Fatalf("refusal did not refresh success baseline: %d %v", baseline, err)
		}
		wants := []time.Duration{15 * time.Minute, 30 * time.Minute, time.Hour}[i]
		if planned != at.Add(wants).UnixMilli() {
			t.Fatalf("individual refusal backoff did not increase: round=%d", i+1)
		}
		peer := fmt.Sprintf("peer-%d", i)
		queueTestEvent(t, m, r, peer, "accepted-body", at)
		if j, err := m.claimAt(ctx, at.Add(channelProbeInterval-time.Second)); err != nil || j.key != "" {
			t.Fatalf("rejection cleared channel probe limit: %v", err)
		}
		probe := at.Add(channelProbeInterval)
		j = mustClaimAt(t, m, probe)
		if j.rows[0].eventID != peer {
			t.Fatal("poisoned notification blocked fresh probe")
		}
		if got := processTestJob(t, m, j, probe); got != nil {
			t.Fatal(got)
		}
		if err := m.DB.QueryRowContext(ctx, `SELECT refusal_rounds,status FROM alert_deliveries WHERE event_id='refused'`).Scan(&rounds, &status); err != nil || rounds != i+1 || (status == "failed") != (i == 2) {
			t.Fatalf("expected exactly one confirmed round and terminal only after three: rounds=%d status=%s err=%v", rounds, status, err)
		}
		at = at.Add(wants)
	}
	queueTestEvent(t, m, r, "last-good", "good", at)
	if got := processTestJob(t, m, mustClaimAt(t, m, at), at); got != nil {
		t.Fatal(got)
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='sent'`, 4)
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='failed'`, 1)
	if body := call(t, m.listChannels, "", "", 200); !strings.Contains(body, "此通知多次被拒") {
		t.Fatal("channel lost isolated-refusal diagnostic")
	}
}

func TestFlappingChannelDoesNotDiscardGoodAlerts(t *testing.T) {
	for _, medium := range []string{"webhook_403", "smtp_quota_550"} {
		t.Run(medium, func(t *testing.T) {
			m := fixture(t)
			var healthy atomic.Bool
			var c string
			if medium == "smtp_quota_550" {
				c = simpleMailFixture(t, m, []string{"normal"}, nil, func(_ []string, _ string) string {
					if healthy.Load() {
						return "250 accepted"
					}
					return "550 5.7.1 quota reached"
				})
			} else {
				c = webhookFixture(t, m, func(w http.ResponseWriter, _ *http.Request) {
					if healthy.Load() {
						w.WriteHeader(204)
					} else {
						w.WriteHeader(403)
					}
				})
			}
			r, _ := create(t, m.createRule, `{"name":"flap","type":"deploy_failed","channel_ids":["`+c+`"]}`)
			now := time.Now().Truncate(time.Millisecond)
			queueTestEvent(t, m, r, "a", "valid", now)
			queueTestEvent(t, m, r, "b", "valid", now)
			step := func(minute int, ok bool) {
				t.Helper()
				healthy.Store(ok)
				at := now.Add(time.Duration(minute) * time.Minute)
				got := processTestJob(t, m, mustClaimAt(t, m, at), at)
				if (got == nil) != ok {
					t.Fatalf("provider result at %d min = %v", minute, got)
				}
			}
			step(0, false)
			step(15, false)
			queueTestEvent(t, m, r, "brief1", "valid", now.Add(30*time.Minute))
			step(30, true)
			step(30, false)
			step(45, false)
			queueTestEvent(t, m, r, "brief2", "valid", now.Add(60*time.Minute))
			step(60, true)
			step(60, false)
			step(75, false)
			count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='failed'`, 0)
			count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='pending'`, 2)
			step(150, true)
			step(150, true)
			count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='sent'`, 4)
		})
	}
}

func TestBrokenChannelKeepsPendingAndProbes(t *testing.T) {
	m := fixture(t)
	ctx := t.Context()
	var healthy atomic.Bool
	c := webhookFixture(t, m, func(w http.ResponseWriter, _ *http.Request) {
		if healthy.Load() {
			w.WriteHeader(204)
		} else {
			w.WriteHeader(400)
		}
	})
	r, _ := create(t, m.createRule, `{"name":"outage","type":"deploy_failed","channel_ids":["`+c+`"]}`)
	now := time.Now().Truncate(time.Millisecond)
	queueTestEvent(t, m, r, "old", "old", now.Add(-25*time.Hour))
	queueTestEvent(t, m, r, "new", "new", now)
	for i := range 5 {
		at := now.Add(time.Duration(i) * channelProbeInterval)
		if got := processTestJob(t, m, mustClaimAt(t, m, at), at); got == nil || got.class != deliveryConfig {
			t.Fatalf("broken channel: %v", got)
		}
		if j, err := m.claimAt(ctx, at.Add(channelProbeInterval-time.Second)); err != nil || j.key != "" {
			t.Fatalf("probe cadenced incorrectly: %v", err)
		}
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='pending'`, 2)
	healthy.Store(true)
	at := now.Add(3 * time.Hour)
	for range 2 {
		if got := processTestJob(t, m, mustClaimAt(t, m, at), at); got != nil {
			t.Fatal(got)
		}
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='sent'`, 2)
}

// A small implicit-TLS SMTP service for exercising envelope recipients and
// deciding on DATA responses; only loopback inside the test container.
func simpleMailFixture(t *testing.T, m *Module, users []string, rcpt func(string) bool, data func([]string, string) string) string {
	t.Helper()
	tlsHTTP := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(tlsHTTP.Close)
	roots := x509.NewCertPool()
	roots.AddCert(tlsHTTP.Certificate())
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
							fmt.Fprint(wire, "450 retry later\r\n")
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
	for _, gate := range []string{"lease", "rate", "probe"} {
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
				_, err = writer.ExecContext(ctx, `UPDATE alert_channels SET probe_until=?,probe_started_at=?`, later.Add(channelProbeInterval).UnixMilli(), later.UnixMilli())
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
	queueTestEvent(t, m, r, "recent", "recent", now)
	queueTestEvent(t, m, r, "digest-window", "digest-window", now.Add(-25*time.Hour))
	exec(t, m, `UPDATE alert_deliveries SET lease_id='active-worker',lease_until=? WHERE event_id='active'`, now.Add(deliveryLease).UnixMilli())
	if err := m.prune(ctx, now); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := m.DB.QueryRowContext(ctx, `SELECT count(*) FROM alert_deliveries WHERE status='failed'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("retention did not expire only unleased old deliveries: %d %v", n, err)
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='pending'`, 3)
	if body := call(t, m.listChannels, "", "", 200); !strings.Contains(body, "作废 2 条") {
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
			return "550 5.7.1 policy denied"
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
	if got := processTestJob(t, m, mustClaimAt(t, m, at), at); got == nil || got.class != deliveryConfig {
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
	}
	mu.Lock()
	defer mu.Unlock()
	if counts["normal@example.com"] != 1 || counts["grey@example.com"] != 2 {
		t.Fatalf("split repeated accepted recipients: %v", counts)
	}
}

func TestIntermittent403DoesNotDiscardNormalNotification(t *testing.T) {
	m := fixture(t)
	var broken atomic.Bool
	c := webhookFixture(t, m, func(w http.ResponseWriter, r *http.Request) {
		var n notification
		_ = json.NewDecoder(r.Body).Decode(&n)
		if n.TargetID == "intermittent" && broken.Load() {
			w.WriteHeader(403)
			return
		}
		w.WriteHeader(204)
	})
	r, _ := create(t, m.createRule, `{"name":"intermittent","type":"deploy_failed","channel_ids":["`+c+`"]}`)
	now := time.Now().Truncate(time.Millisecond)
	queueTestEvent(t, m, r, "intermittent", "valid", now)
	for i, at := range []time.Time{now, now.Add(15 * time.Minute)} {
		broken.Store(true)
		if got := processTestJob(t, m, mustClaimAt(t, m, at), at); got == nil || got.class != deliveryConfig {
			t.Fatal("expected intermittent 403", got)
		}
		peer := fmt.Sprintf("other-%d", i)
		queueTestEvent(t, m, r, peer, "valid", at)
		probe := at.Add(15 * time.Minute)
		if got := processTestJob(t, m, mustClaimAt(t, m, probe), probe); got != nil {
			t.Fatal(got)
		}
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE event_id='intermittent' AND status='pending' AND refusal_rounds=2`, 1)
	broken.Store(false)
	at := now.Add(45 * time.Minute)
	if got := processTestJob(t, m, mustClaimAt(t, m, at), at); got != nil {
		t.Fatal(got)
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='sent'`, 3)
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
	for range 2 {
		j, err := m.claimAt(ctx, now.Add(5*time.Second))
		if err != nil || len(j.rows) != 1 || j.digested {
			t.Fatalf("rejected ordinary batch was not split: %v", err)
		}
		if got := processTestJob(t, m, j, now.Add(5*time.Second)); got != nil {
			t.Fatal(got)
		}
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='sent'`, 2)
}
