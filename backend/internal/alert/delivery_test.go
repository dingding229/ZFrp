package alert

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
)

func TestPrivateTargets(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "0.0.0.0", "10.1.2.3", "172.16.0.1", "192.168.0.1", "169.254.169.254", "169.254.170.2", "100.100.100.200", "168.63.129.16", "224.0.0.1", "::1", "::", "fc00::1", "fd00:ec2::254", "fe80::1%eth0", "::ffff:127.0.0.1", "::ffff:169.254.169.254", "64:ff9b::a00:1", "2002:a00:1::1"} {
		if publicIP(netip.MustParseAddr(s)) {
			t.Errorf("allowed %s", s)
		}
	}
	for _, s := range []string{"8.8.8.8", "2606:4700::1111", "::ffff:8.8.8.8"} {
		if !publicIP(netip.MustParseAddr(s)) {
			t.Errorf("blocked %s", s)
		}
	}
	lookups, dials := 0, 0
	resolver := func(context.Context, string, string) ([]netip.Addr, error) {
		lookups++
		if lookups == 1 {
			return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("::ffff:127.0.0.1")}, nil
	}
	dial := guardedDial(resolver, func(_ context.Context, _ string, host string) (net.Conn, error) {
		dials++
		if host != "8.8.8.8:8443" {
			t.Errorf("dial was not pinned: %q", host)
		}
		return nil, errors.New("network error")
	}, nil)
	if _, err := dial(t.Context(), "tcp", "mock.example:8443"); err == nil || errors.Is(err, errWebhookIP) {
		t.Fatal("public retry did not dial once", err)
	}
	if _, err := dial(t.Context(), "tcp", "mock.example:8443"); !errors.Is(err, errWebhookIP) || dials != 1 {
		t.Fatal("rebound mixed answer was not blocked", err)
	}
}

func smtpFixture(t *testing.T, cert tls.Certificate, implicit bool, received *atomic.Int32, requests *atomic.Int32, observe ...func(string)) int {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { listener.Close(); <-done })
	settings := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			func() {
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(3 * time.Second))
				requests.Add(1)
				encrypted := implicit
				if implicit {
					conn = tls.Server(conn, settings)
				}
				reader := bufio.NewReader(conn)
				fmt.Fprint(conn, "220 test ESMTP\r\n")
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					verb, _, _ := strings.Cut(strings.TrimSpace(line), " ")
					switch verb {
					case "EHLO", "HELO":
						if encrypted {
							fmt.Fprint(conn, "250-test\r\n250 AUTH PLAIN\r\n")
						} else {
							fmt.Fprint(conn, "250-test\r\n250 STARTTLS\r\n")
						}
					case "STARTTLS":
						fmt.Fprint(conn, "220 ready\r\n")
						conn = tls.Server(conn, settings)
						reader.Reset(conn)
						encrypted = true
					case "AUTH":
						if !encrypted || !strings.Contains(line, "AHUAc2VjcmV0") {
							fmt.Fprint(conn, "535 wrong smtp-secret\r\n")
							continue
						}
						fmt.Fprint(conn, "235 ok\r\n")
					case "MAIL", "RCPT":
						if verb == "RCPT" && len(observe) > 0 {
							observe[0](line)
						}
						if verb == "RCPT" && strings.Contains(line, "grey@") && requests.Load() == 1 {
							fmt.Fprint(conn, "450 temporary-recipient-marker\r\n")
						} else if verb == "RCPT" && strings.Contains(line, "denied@") {
							fmt.Fprint(conn, "550 denied-recipient-marker\r\n")
						} else {
							fmt.Fprint(conn, "250 ok\r\n")
						}
					case "DATA":
						fmt.Fprint(conn, "354 send\r\n")
						var mail strings.Builder
						for {
							line, err := reader.ReadString('\n')
							if err != nil {
								return
							}
							if line == ".\r\n" {
								break
							}
							mail.WriteString(line)
						}
						if !strings.Contains(mail.String(), "WkZycA==") || !strings.Contains(mail.String(), "\r\nDate: ") || !strings.Contains(mail.String(), "\r\nMessage-ID: <") || strings.Contains(mail.String(), "denied@") {
							fmt.Fprint(conn, "550 unexpected content\r\n")
							continue
						}
						if !implicit && requests.Load() == 1 {
							fmt.Fprint(conn, "451 retry smtp-secret\r\n")
							continue
						}
						received.Add(1)
						fmt.Fprint(conn, "250 queued\r\n")
					default:
						fmt.Fprint(conn, "250 ok\r\n")
					}
				}
			}()
		}
	}()
	return listener.Addr().(*net.TCPAddr).Port
}

func TestRealTransportsAndPersistentRetry(t *testing.T) {
	m := fixture(t)
	var hitHook, hitTG, redirectHit, mailReceived, mailAttempts, tlsReceived, tlsAttempts atomic.Int32
	tlsHTTP := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer tlsHTTP.Close()
	ca := x509.NewCertPool()
	ca.AddCert(tlsHTTP.Certificate())
	m.sender.smtpDial = (&net.Dialer{}).DialContext // local SMTP fixture only
	m.sender.smtpTLS = &tls.Config{RootCAs: ca, MinVersion: tls.VersionTLS12}
	smtpPort := smtpFixture(t, tlsHTTP.TLS.Certificates[0], false, &mailReceived, &mailAttempts)
	implicitPort := smtpFixture(t, tlsHTTP.TLS.Certificates[0], true, &tlsReceived, &tlsAttempts)
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/hook/private-token":
			mac := hmac.New(sha256.New, []byte("hook-secret"))
			mac.Write(b)
			if r.Header.Get("X-ZFrp-Signature") != hex.EncodeToString(mac.Sum(nil)) {
				w.WriteHeader(400)
				return
			}
			if hitHook.Add(1) == 1 {
				http.Error(w, "private-token hook-secret", 503)
				return
			}
			w.WriteHeader(204)
		case "/bottelegram-token/sendMessage":
			if !strings.Contains(string(b), `"chat_id":"42"`) {
				w.WriteHeader(400)
				return
			}
			if hitTG.Add(1) == 1 {
				http.Error(w, "telegram-token", 503)
				return
			}
			fmt.Fprint(w, `{"ok":true}`)
		case "/redirect":
			http.Redirect(w, r, "http://127.0.0.1/redirected", 302)
		case "/redirected":
			redirectHit.Add(1)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mock.Close()
	m.sender.telegramBase = mock.URL
	m.sender.webhook.Transport = &http.Transport{DialContext: guardedDial(func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}, func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, mock.Listener.Addr().String())
	}, nil)}
	c1, _ := create(t, m.createChannel, `{"name":"hook","type":"webhook","webhook":{"url":"http://mock.example/hook/private-token?auth=private-query","signing_secret":"hook-secret"}}`)
	c2, _ := create(t, m.createChannel, `{"name":"tg","type":"telegram","telegram":{"chat_id":"42","bot_token":"telegram-token"}}`)
	email := func(name, security string, port int) string {
		key, _ := create(t, m.createChannel, `{"name":"`+name+`","type":"email","email":{"host":"127.0.0.1","port":`+strconv.Itoa(port)+`,"security":"`+security+`","from":"from@example.com","to":["to@example.com"],"username":"u","password":"secret"}}`)
		return key
	}
	c3 := email("smtp", "starttls", smtpPort)
	c4 := email("implicit", "tls", implicitPort)
	ruleID, _ := create(t, m.createRule, `{"type":"node_offline","name":"test","channel_ids":["`+strings.Join([]string{c1, c2, c3, c4}, `","`)+`"]}`)
	now := time.Now().Truncate(time.Millisecond)
	ctx := t.Context()
	exec(t, m, `INSERT INTO alert_events(id,rule_id,rule_type,target_type,target_id,status,message,fired_at) VALUES('fixture',?,'node_offline','node','nod_1','firing','ZFrp',?)`, ruleID, now.UnixMilli())
	if err := enqueue(ctx, m.DB, ruleID, "fixture", "firing", now.Add(-batchWindow).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	sendDue := func(at time.Time, n int) {
		t.Helper()
		for range n {
			j, err := m.claimAt(ctx, at)
			if err != nil || j.key == "" {
				t.Fatalf("claim failed: %v", err)
			}
			result := m.deliver(ctx, j)
			reason := ""
			if result != nil {
				reason = result.message
			}
			for _, needle := range []string{"private-token", "private-query", "hook-secret", "telegram-token", "smtp-secret"} {
				if strings.Contains(reason, needle) {
					t.Fatal("unsanitized provider error")
				}
			}
			if err = m.finish(ctx, j, at, result); err != nil {
				t.Fatal(err)
			}
		}
	}
	sendDue(now, 4)
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='pending' AND attempts=1 AND last_error<>''`, 3)
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='sent' AND attempts=1`, 1)
	if j, err := m.claimAt(ctx, now.Add(4*time.Second)); j.key != "" || err != nil {
		t.Fatalf("early retry: %v", err)
	}
	sender := m.sender
	m = New(m.Deps)
	m.sender = sender
	sendDue(now.Add(5*time.Second), 3)
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='sent'`, 4)
	if hitHook.Load() != 2 || hitTG.Load() != 2 || mailReceived.Load() != 1 || mailAttempts.Load() != 2 || tlsReceived.Load() != 1 {
		t.Fatal("transport fixture did not see expected requests")
	}
	red, _ := create(t, m.createChannel, `{"name":"redirect","type":"webhook","webhook":{"url":"http://mock.example/redirect"}}`)
	req := httptest.NewRequest("POST", "/", nil)
	req.SetPathValue("id", red)
	if err := m.testChannel(httptest.NewRecorder(), req); err == nil || !strings.Contains(err.Error(), "不跟随重定向") || redirectHit.Load() != 0 {
		t.Fatalf("redirect not safely refused: %v", err)
	}
}

func TestEndpointPatchRequiresSecretAndAuditIsSafe(t *testing.T) {
	m := fixture(t)
	m.Audit = auth.New(auth.Deps{DB: m.DB})
	c, _ := create(t, m.createChannel, `{"name":"smtp","type":"email","email":{"host":"mail.example.com","port":587,"security":"starttls","username":"mailer","password":"smtp-private-marker","from":"from@example.com","to":["to@example.com"]}}`)
	h, _ := create(t, m.createChannel, `{"name":"hook","type":"webhook","webhook":{"url":"https://example.com/private-marker","signing_secret":"hook-private-marker"}}`)
	for _, v := range []struct{ key, body string }{{c, `{"email":{"host":"changed.example.com"}}`}, {c, `{"email":{"port":465,"password":null}}`}, {c, `{"email":{"security":"tls"}}`}, {c, `{"email":{"username":"other"}}`}, {h, `{"webhook":{"url":"https://example.com/different"}}`}} {
		r := httptest.NewRequest("PATCH", "/", strings.NewReader(v.body))
		r.SetPathValue("id", v.key)
		if err := m.updateChannel(httptest.NewRecorder(), r); err == nil || apierr.From(err).Status != 422 {
			t.Fatalf("secret rebind: %v", err)
		}
	}
	call(t, m.updateChannel, c, `{"email":{"host":"changed.example.com","password":"new-private-marker"}}`, 200)
	call(t, m.updateChannel, h, `{"webhook":{"url":"https://example.com/different","signing_secret":""}}`, 200)
	count(t, m, `SELECT count(*) FROM audit_logs WHERE action IN ('alert_channel.create','alert_channel.update')`, 4)
	count(t, m, `SELECT count(*) FROM audit_logs WHERE detail LIKE '%private-marker%' OR detail LIKE '%example.com%'`, 0)
}

func TestChannelPauseBatchRetryAndMergedRecovery(t *testing.T) {
	m := fixture(t)
	ctx := t.Context()
	c, _ := create(t, m.createChannel, `{"name":"tg","type":"telegram","telegram":{"chat_id":"42","bot_token":"dummy"}}`)
	key, _ := create(t, m.createRule, `{"name":"nodes","type":"node_offline","channel_ids":["`+c+`"]}`)
	now := time.Now().Truncate(time.Millisecond)
	for _, event := range []string{"one", "two", "three"} {
		exec(t, m, `INSERT INTO alert_events(id,rule_id,rule_type,target_type,target_id,status,message,fired_at,rule_name) VALUES(?,?,'node_offline','node',?,'firing','down',?,'nodes')`, event, key, event, now.UnixMilli())
		if err := enqueue(ctx, m.DB, key, event, "firing", now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	var hits atomic.Int32
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch hits.Add(1) {
		case 1:
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(429)
			fmt.Fprint(w, `{"ok":false,"error_code":429,"parameters":{"retry_after":120}}`)
		case 2:
			w.WriteHeader(503)
		default:
			fmt.Fprint(w, `{"ok":true}`)
		}
	}))
	defer mock.Close()
	m.sender.telegramBase = mock.URL
	next := func(at time.Time) job {
		t.Helper()
		j, err := m.claimAt(ctx, at)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	finish := func(j job, at time.Time) {
		t.Helper()
		if err := m.finish(ctx, j, at, m.deliver(ctx, j)); err != nil {
			t.Fatal(err)
		}
	}
	first := now.Add(batchWindow)
	j := next(first)
	if len(j.rows) != 3 || !strings.Contains(j.payload.Message, "3 条") {
		t.Fatal("expected grouped node failures")
	}
	batch := j.payload.ID
	finish(j, first)
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='pending' AND attempts=0`, 3)
	if trial := next(first.Add(119 * time.Second)); trial.key != "" {
		t.Fatal("429 did not pause channel")
	}
	j = next(first.Add(10 * time.Minute))
	if j.payload.ID != batch {
		t.Fatal("batch retry ID changed")
	}
	finish(j, first.Add(10*time.Minute))
	exec(t, m, `UPDATE alert_events SET status='resolved',resolved_at=? WHERE id='one'`, first.Add(10*time.Minute).UnixMilli())
	if err := enqueue(ctx, m.DB, key, "one", "resolved", first.Add(10*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	j = next(first.Add(10 * time.Minute))
	if j.key != "" {
		t.Fatal("recovery bypassed pending firing")
	}
	j = next(first.Add(10*time.Minute + 5*time.Second))
	if len(j.rows) != 3 || !strings.Contains(j.payload.Message, "已恢复") {
		t.Fatalf("missing merged batch: %+v", j.payload)
	}
	finish(j, first.Add(10*time.Minute+5*time.Second))
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='sent'`, 3)

}

func TestOnInterfacePublicAddressAndConfigProbe(t *testing.T) {
	dial := guardedDial(nil, func(context.Context, string, string) (net.Conn, error) {
		t.Error("dialed our own public address")
		return nil, errors.New("unexpected dial")
	}, func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP("8.8.8.8"), Mask: net.CIDRMask(32, 32)}}, nil
	})
	if _, err := dial(t.Context(), "tcp", "8.8.8.8:80"); !errors.Is(err, errWebhookIP) {
		t.Fatalf("local public address was not blocked: %v", err)
	}
	m := fixture(t)
	ctx := t.Context()
	c, created := create(t, m.createChannel, `{"name":"tg","type":"telegram","telegram":{"chat_id":"42","bot_token":"dummy"}}`)
	if !strings.Contains(created, `"last_error":null`) || !strings.Contains(created, `"last_error_at":null`) {
		t.Fatal("new channel has an error or no nullable properties")
	}

	r, _ := create(t, m.createRule, `{"name":"deploy","type":"deploy_failed","channel_ids":["`+c+`"]}`)
	now := time.Now().Truncate(time.Millisecond)
	exec(t, m, `INSERT INTO alert_events(id,rule_id,rule_type,target_type,target_id,status,message,fired_at) VALUES('one',?,'deploy_failed','instance','ins_1','firing','error',?)`, r, now.UnixMilli())
	if err := enqueue(ctx, m.DB, r, "one", "firing", now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			http.Error(w, "private-credential-marker", 404)
			return
		}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer mock.Close()
	m.sender.telegramBase = mock.URL
	j, err := m.claimAt(ctx, now)
	if err != nil || j.key == "" {
		t.Fatal("claim", err)
	}
	if err := m.finish(ctx, j, now, m.deliver(ctx, j)); err != nil {
		t.Fatal(err)
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='pending' AND attempts=1`, 1)
	body := call(t, m.listChannels, "", "", 200)
	if !strings.Contains(body, "HTTP 404") || strings.Contains(body, "private-credential-marker") || !strings.Contains(body, now.UTC().Format(time.RFC3339Nano)) {
		t.Fatal("channel diagnostics not safely exposed")
	}
	exec(t, m, `INSERT INTO alert_events(id,rule_id,rule_type,target_type,target_id,status,message,fired_at) VALUES('two',?,'deploy_failed','instance','ins_2','firing','error',?)`, r, now.UnixMilli())
	if err := enqueue(ctx, m.DB, r, "two", "firing", now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if j, err := m.claimAt(ctx, now.Add(channelFreshInterval-time.Second)); err != nil || j.key != "" {
		t.Fatalf("fresh gate failed: %+v %v", j, err)
	}
	for _, at := range []time.Time{now.Add(channelFreshInterval), now.Add(channelProbeInterval)} {
		if result := processTestJob(t, m, mustClaimAt(t, m, at), at); result != nil {
			t.Fatal(result)
		}
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='sent'`, 2)
	count(t, m, `SELECT count(*) FROM alert_channels WHERE config_blocked=0 AND last_error='' AND last_error_at IS NULL`, 1)
	body = call(t, m.listChannels, "", "", 200)
	if !strings.Contains(body, `"last_error":null`) || !strings.Contains(body, `"last_error_at":null`) {
		t.Fatal("successful probe left prior error diagnostics")
	}

}

func TestTenMinuteOutageThenRetryAndExpiry(t *testing.T) {
	m := fixture(t)
	ctx := t.Context()
	c, _ := create(t, m.createChannel, `{"name":"tg","type":"telegram","telegram":{"chat_id":"42","bot_token":"dummy"}}`)
	r, _ := create(t, m.createRule, `{"name":"deploy","type":"deploy_failed","channel_ids":["`+c+`"]}`)
	now := time.Now().Truncate(time.Millisecond)
	add := func(e string) {
		exec(t, m, `INSERT INTO alert_events(id,rule_id,rule_type,target_type,target_id,status,message,fired_at) VALUES(?,?,'deploy_failed','instance',?,'firing','error',?)`, e, r, e, now.UnixMilli())
		if err := enqueue(ctx, m.DB, r, e, "firing", now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	add("outage")
	at := now
	for at.Sub(now) < 10*time.Minute {
		j, err := m.claimAt(ctx, at)
		if err != nil || j.key == "" {
			t.Fatalf("outage claim %v %v", at.Sub(now), err)
		}
		if err := m.finish(ctx, j, at, failure(deliveryRetry, "网络不可用")); err != nil {
			t.Fatal(err)
		}
		at = at.Add(retryAfter(j.attempts + 1))
	}
	j, err := m.claimAt(ctx, at)
	if err != nil || j.attempts < 5 {
		t.Fatalf("retry was stopped early: %+v %v", j, err)
	}
	if err := m.finish(ctx, j, at, nil); err != nil {
		t.Fatal(err)
	}
	for i := range 23 {
		add(fmt.Sprintf("expiry_%02d", i))
	}
	expiredAt := now.Add(deliveryHorizon)
	if err := m.maintain(ctx, expiredAt); err != nil {
		t.Fatal(err)
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='pending'`, 23)
	j, err = m.claimAt(ctx, expiredAt)
	if err != nil || j.payload.Kind != "digest" || len(j.payload.Targets) != 23 || !strings.Contains(j.payload.Message, "总计 23 条") || !strings.Contains(j.payload.Message, "省略 3 条") {
		t.Fatalf("invalid expiry digest: %+v %v", j.payload, err)
	}
	if err := m.finish(ctx, j, expiredAt, nil); err != nil {
		t.Fatal(err)
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='sent'`, 24)

}

func TestTemporarySMTPRecipientIsRetriedWithoutRedelivery(t *testing.T) {
	m := fixture(t)
	ctx := t.Context()
	tlsHTTP := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer tlsHTTP.Close()
	roots := x509.NewCertPool()
	roots.AddCert(tlsHTTP.Certificate())
	m.sender.smtpDial = (&net.Dialer{}).DialContext // local SMTP fixture only
	m.sender.smtpTLS = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	var stable, grey, received, requests atomic.Int32
	port := smtpFixture(t, tlsHTTP.TLS.Certificates[0], true, &received, &requests, func(line string) {
		if strings.Contains(line, "grey@") {
			grey.Add(1)
		} else {
			stable.Add(1)
		}
	})
	c, _ := create(t, m.createChannel, `{"name":"smtp","type":"email","email":{"host":"127.0.0.1","port":`+strconv.Itoa(port)+`,"security":"tls","from":"from@example.com","to":["normal@example.com","grey@example.com"],"username":"u","password":"secret"}}`)
	r, _ := create(t, m.createRule, `{"name":"deploy","type":"deploy_failed","channel_ids":["`+c+`"]}`)
	now := time.Now().Truncate(time.Millisecond)
	exec(t, m, `INSERT INTO alert_events(id,rule_id,rule_type,target_type,target_id,status,message,fired_at) VALUES('grey',?,'deploy_failed','instance','ins_1','firing','ZFrp',?)`, r, now.UnixMilli())
	if err := enqueue(ctx, m.DB, r, "grey", "firing", now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	j, err := m.claimAt(ctx, now)
	if err != nil || j.key == "" {
		t.Fatal("claim", err)
	}
	result := m.deliver(ctx, j)
	if result == nil || result.class != deliveryPartialRetry {
		t.Fatalf("first delivery: %v", result)
	}
	if err := m.finish(ctx, j, now, result); err != nil {
		t.Fatal(err)
	}
	call(t, m.updateChannel, c, `{"name":"renamed after partial delivery"}`, 200)
	sender := m.sender
	m = New(m.Deps)
	m.sender = sender
	at := now.Add(5 * time.Second)
	j, err = m.claimAt(ctx, at)
	if err != nil || len(j.payload.recipients) != 1 {
		t.Fatal("resume SMTP subset", err)
	}
	result = m.deliver(ctx, j)
	if result != nil {
		t.Fatal(result)
	}
	if err := m.finish(ctx, j, at, result); err != nil {
		t.Fatal(err)
	}
	if stable.Load() != 1 || grey.Load() != 2 || received.Load() != 2 {
		t.Fatalf("recipient attempts: normal=%d grey=%d received=%d", stable.Load(), grey.Load(), received.Load())
	}
}

func TestMessageRejectionStaysPendingAndConfigChangeClearsPause(t *testing.T) {
	m := fixture(t)
	ctx := t.Context()
	c, _ := create(t, m.createChannel, `{"name":"tg","type":"telegram","telegram":{"chat_id":"42","bot_token":"fixture"}}`)
	key, _ := create(t, m.createRule, `{"name":"deploy","type":"deploy_failed","channel_ids":["`+c+`"]}`)
	now := time.Now().Truncate(time.Millisecond)
	for _, e := range []string{"one", "two"} {
		exec(t, m, `INSERT INTO alert_events(id,rule_id,rule_type,target_type,target_id,status,message,fired_at) VALUES(?,?,'deploy_failed','instance',?,'firing','ZFrp',?)`, e, key, e, now.UnixMilli())
		if err := enqueue(ctx, m.DB, key, e, "firing", now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	var hits atomic.Int32
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: message is too long: do-not-expose"}`)
			return
		}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer mock.Close()
	m.sender.telegramBase = mock.URL
	for i, at := range []time.Time{now, now.Add(channelFreshInterval)} {
		j, err := m.claimAt(ctx, at)
		if err != nil || j.key == "" {
			t.Fatal("pending message blocked", err)
		}
		got := m.deliver(ctx, j)
		if i == 0 && (got == nil || got.class != deliveryMessage || strings.Contains(got.message, "do-not-expose")) {
			t.Fatalf("content rejection: %v", got)
		}
		if i == 1 && got != nil {
			t.Fatal(got)
		}
		if err := m.finish(ctx, j, at, got); err != nil {
			t.Fatal(err)
		}
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='pending'`, 1)
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='sent'`, 1)
	count(t, m, `SELECT count(*) FROM alert_channels WHERE config_blocked=0 AND last_error=''`, 1)
	exec(t, m, `UPDATE alert_channels SET pause_until=?,pause_started_at=?,probe_until=?,probe_started_at=?,config_blocked=1,last_error='paused' WHERE id=?`, now.Add(time.Hour).UnixMilli(), now.UnixMilli(), now.Add(time.Minute).UnixMilli(), now.UnixMilli(), c)
	call(t, m.updateChannel, c, `{"telegram":{"bot_token":"replacement"}}`, 200)
	count(t, m, `SELECT count(*) FROM alert_channels WHERE pause_until IS NULL AND probe_until IS NULL AND config_blocked=0 AND last_error=''`, 1)
}

func (m *Module) claimAt(ctx context.Context, at time.Time) (job, error) {
	return m.claimWithClock(ctx, func() time.Time { return at })
}

func TestSMTPAddressPolicy(t *testing.T) {
	if err := newSender().sendMail(t.Context(), emailConfig{Host: "::ffff:127.0.0.1", Port: 587}, notification{}); err == nil || err.class != deliveryConfig || err.message != errSMTPIP.Error() {
		t.Fatalf("default sender didn't reject the address before dialing: %v", err)
	}
	local := func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP("10.2.3.4"), Mask: net.CIDRMask(24, 32)}}, nil
	}
	for _, raw := range []string{"127.0.0.1", "::1", "::ffff:127.0.0.1", "0.0.0.0", "0.9.8.7", "::ffff:0.9.8.7", "240.0.0.1", "::ffff:254.1.2.3", "::", "169.254.169.254", "::ffff:169.254.169.254", "fe80::1", "224.1.0.1", "ff02::1", "fd00:ec2::254", "100.100.100.200", "10.2.3.4", "::ffff:10.2.3.4"} {
		t.Run(raw, func(t *testing.T) {
			resolve := func(context.Context, string, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("10.2.3.9"), netip.MustParseAddr(raw)}, nil
			}
			connect := func(context.Context, string, string) (net.Conn, error) {
				t.Fatal("blocked DNS answer must not dial any addresses")
				return nil, nil
			}
			dial := filteredDial(resolve, connect, local, smtpIP, errSMTPIP, errSMTPDNS)
			for _, address := range []string{net.JoinHostPort(raw, "587"), "mail.internal:587"} {
				if _, err := dial(t.Context(), "tcp", address); !errors.Is(err, errSMTPIP) {
					t.Fatalf("%s: %v", address, err)
				}
			}
		})
	}
	var lookups, dials int
	resolve := func(_ context.Context, network, host string) ([]netip.Addr, error) {
		lookups++
		if network != "ip" || host != "mail.internal" {
			t.Fatalf("unexpected lookup: %s %s", network, host)
		}
		return []netip.Addr{netip.MustParseAddr("::ffff:10.2.3.9"), netip.MustParseAddr("fd00::1")}, nil
	}
	connect := func(_ context.Context, network, addr string) (net.Conn, error) {
		dials++
		if network != "tcp" || dials == 1 && addr != "10.2.3.9:587" || dials == 2 && addr != "[fd00::1]:587" {
			t.Fatalf("unexpected dial: %s %s", network, addr)
		}
		if dials == 1 {
			return nil, errors.New("unreachable")
		}
		c, peer := net.Pipe()
		t.Cleanup(func() { peer.Close() })
		return c, nil
	}
	dial := filteredDial(resolve, connect, local, smtpIP, errSMTPIP, errSMTPDNS)
	conn, err := dial(t.Context(), "tcp", "mail.internal:587")
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if lookups != 1 || dials != 2 {
		t.Fatalf("lookups=%d dials=%d", lookups, dials)
	}
}
