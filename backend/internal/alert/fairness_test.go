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

func TestRefusedDigestDoesNotStarveFreshAlerts(t *testing.T) {
	m := fixture(t)
	c := webhookFixture(t, m, func(w http.ResponseWriter, r *http.Request) {
		var n notification
		_ = json.NewDecoder(r.Body).Decode(&n)
		if n.Kind == "digest" {
			w.WriteHeader(400)
			return
		}
		w.WriteHeader(204)
	})
	probeFairness(t, m, c, true)
}

func TestRejectedSMTPMessageDoesNotStarveFreshAlerts(t *testing.T) {
	m := fixture(t)
	c := simpleMailFixture(t, m, []string{"normal"}, nil, func(_ []string, text string) string {
		if strings.Contains(text, "refused-body") {
			return "550 5.7.1 policy denied"
		}
		return "250 accepted"
	})
	probeFairness(t, m, c, false)
}

func probeFairness(t *testing.T, m *Module, c string, digest bool) {
	t.Helper()
	ctx := t.Context()
	r, _ := create(t, m.createRule, `{"name":"fair","type":"deploy_failed","channel_ids":["`+c+`"]}`)
	now := time.Now().Truncate(time.Millisecond)
	old := now
	if digest {
		old = now.Add(-25 * time.Hour)
	}
	queueTestEvent(t, m, r, "refused", "refused-body", old)
	// First rejection cannot distinguish a poisoned payload from a bad channel.
	j := mustClaimAt(t, m, now)
	if got := processTestJob(t, m, j, now); got == nil || got.class != deliveryConfig {
		t.Fatalf("expected config-class refusal, got %v", got)
	}
	queueTestEvent(t, m, r, "fresh", "accepted-body", now.Add(time.Second))
	probe := now.Add(channelProbeInterval)
	if j, err := m.claimAt(ctx, probe.Add(-time.Second)); err != nil || j.key != "" {
		t.Fatalf("channel probe backoff was bypassed: %v", err)
	}
	j = mustClaimAt(t, m, probe)
	if j.rows[0].eventID != "fresh" {
		t.Fatalf("poisoned notification blocked fresh probe: %s", j.rows[0].eventID)
	}
	if got := processTestJob(t, m, j, probe); got != nil {
		t.Fatal(got)
	}
	j = mustClaimAt(t, m, probe)
	if j.rows[0].eventID != "refused" {
		t.Fatal("lost first notification before retry")
	}
	if got := processTestJob(t, m, j, probe); got == nil || got.class != deliveryConfig {
		t.Fatalf("expected repeated refusal, got %v", got)
	}
	var status string
	if err := m.DB.QueryRowContext(ctx, `SELECT status FROM alert_deliveries WHERE event_id='refused'`).Scan(&status); err != nil || status != "failed" {
		t.Fatalf("repeatedly refused notification was not finished: %s %v", status, err)
	}
	queueTestEvent(t, m, r, "second", "accepted-body", probe)
	if got := processTestJob(t, m, mustClaimAt(t, m, probe), probe); got != nil {
		t.Fatal(got)
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='sent'`, 2)
	if body := call(t, m.listChannels, "", "", 200); !strings.Contains(body, "此通知多次被拒") {
		t.Fatal("channel lost the isolated-refusal diagnostic")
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
	at := now.Add(5 * channelProbeInterval)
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
		queueTestEvent(t, m, r, key, key, now.Add(-48*time.Hour))
	}
	queueTestEvent(t, m, r, "recent", "recent", now)
	exec(t, m, `UPDATE alert_deliveries SET lease_id='active-worker',lease_until=? WHERE event_id='active'`, now.Add(deliveryLease).UnixMilli())
	if err := m.prune(ctx, now); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := m.DB.QueryRowContext(ctx, `SELECT count(*) FROM alert_deliveries WHERE status='failed'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("retention did not expire only unleased old deliveries: %d %v", n, err)
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='pending'`, 2)
	if body := call(t, m.listChannels, "", "", 200); !strings.Contains(body, "作废 2 条") {
		t.Fatal("retention dropped the channel diagnostic")
	}
}
