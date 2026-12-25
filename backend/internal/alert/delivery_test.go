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
	})
	if _, err := dial(t.Context(), "tcp", "mock.example:8443"); err == nil || errors.Is(err, errWebhookIP) {
		t.Fatal("public retry did not dial once", err)
	}
	if _, err := dial(t.Context(), "tcp", "mock.example:8443"); !errors.Is(err, errWebhookIP) || dials != 1 {
		t.Fatal("rebound mixed answer was not blocked", err)
	}
}

func smtpFixture(t *testing.T, cert tls.Certificate, implicit bool, received *atomic.Int32, requests *atomic.Int32) int {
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
						fmt.Fprint(conn, "250 ok\r\n")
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
						if !strings.Contains(mail.String(), "WkZycA==") {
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
				http.Error(w, "telegram-token", 403)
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
	})}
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
	if err := enqueue(ctx, m.DB, ruleID, "fixture", "firing", now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	sendDue := func(at time.Time, n int) {
		t.Helper()
		for range n {
			j, err := m.claim(ctx, at)
			if err != nil || j.key == "" {
				t.Fatalf("claim failed: %v", err)
			}
			reason, terminal := m.deliver(ctx, j)
			for _, needle := range []string{"private-token", "private-query", "hook-secret", "telegram-token", "smtp-secret"} {
				if strings.Contains(reason, needle) {
					t.Fatal("unsanitized provider error")
				}
			}
			if err = m.finish(ctx, j, at, reason, terminal); err != nil {
				t.Fatal(err)
			}
		}
	}
	sendDue(now, 4)
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='pending' AND attempts=1 AND last_error<>''`, 3)
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='sent' AND attempts=1`, 1)
	if j, err := m.claim(ctx, now.Add(4*time.Second)); j.key != "" || err != nil {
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
	// Force repeated failures; a channel is not eligible after attempt five.
	_, err := m.DB.ExecContext(ctx, `UPDATE alert_deliveries SET status='pending',attempts=4,next_attempt_at=? WHERE channel_id=?`, now.UnixMilli(), c1)
	if err != nil {
		t.Fatal(err)
	}
	j, err := m.claim(ctx, now)
	if err != nil || j.attempts != 5 {
		t.Fatal("final claim", err)
	}
	if err := m.finish(ctx, j, now, "safe failure", false); err != nil {
		t.Fatal(err)
	}
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='failed' AND attempts=5 AND next_attempt_at IS NULL`, 1)
}
