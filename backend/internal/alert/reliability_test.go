package alert

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Tracks both raw and deduplicated receiver views. Comparing these catches
// duplicate dispatch and an ID used for a different successful payload.
type receiptSink struct {
	mu                           sync.Mutex
	op                           func(notification) int
	byID                         map[string]string
	raw, kept                    map[string]int
	messages, digests, conflicts int
}

func newReceiptSink(op func(notification) int) *receiptSink {
	return &receiptSink{op: op, byID: map[string]string{}, raw: map[string]int{}, kept: map[string]int{}}
}
func (s *receiptSink) serve(w http.ResponseWriter, r *http.Request) {
	var n notification
	if json.NewDecoder(r.Body).Decode(&n) != nil {
		w.WriteHeader(400)
		return
	}
	code := s.op(n)
	if code >= 300 {
		if code == 429 {
			w.Header().Set("Retry-After", "60")
		}
		w.WriteHeader(code)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	targets := n.Targets
	if len(targets) == 0 {
		targets = []notificationTarget{{ID: n.TargetID}}
	}
	raw, _ := json.Marshal(n)
	old, seen := s.byID[n.ID]
	if seen && old != string(raw) {
		s.conflicts++
	}
	s.byID[n.ID] = string(raw)
	for _, target := range targets {
		s.raw[target.ID]++
		if !seen {
			s.kept[target.ID]++
		}
	}
	s.messages++
	if n.Kind == "digest" {
		s.digests++
	}
	w.WriteHeader(code)
}
func (s *receiptSink) verify(t *testing.T, wanted int, cap int) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.kept) != wanted || s.conflicts != 0 {
		t.Fatalf("deduplicated %d/%d objects; reused IDs with different content: %d", len(s.kept), wanted, s.conflicts)
	}
	for k, n := range s.raw {
		if n != 1 || s.kept[k] != 1 {
			t.Fatalf("object %s: raw %d, after dedupe %d", k, n, s.kept[k])
		}
	}
	if cap > 0 && s.messages > cap {
		t.Fatalf("message count after recovery = %d, cap %d", s.messages, cap)
	}
}
func drainAt(t *testing.T, m *Module, at time.Time) {
	t.Helper()
	for range 500 {
		j, err := m.claimAt(t.Context(), at)
		if err != nil {
			t.Fatal(err)
		}
		if j.key == "" {
			return
		}
		processTestJob(t, m, j, at)
	}
	t.Fatal("did not drain eligible notifications")
}
func alertTestRule(t *testing.T, m *Module, channel, typ string) string {
	t.Helper()
	r, _ := create(t, m.createRule, `{"name":"regression","type":"`+typ+`","channel_ids":["`+channel+`"]}`)
	return r
}
func allSent(t *testing.T, m *Module, n int) {
	t.Helper()
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='sent'`, n)
	count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status IN ('failed','pending')`, 0)
}

func TestDigestRetriesTogetherAndChangesIDWithContent(t *testing.T) {
	m := fixture(t)
	var healthy atomic.Bool
	sink := newReceiptSink(func(notification) int {
		if healthy.Load() {
			return 204
		}
		return 503
	})
	c := webhookFixture(t, m, sink.serve)
	r := alertTestRule(t, m, c, "deploy_failed")
	now := time.Now().Truncate(time.Millisecond)
	queueTestEvent(t, m, r, "older-1", "first", now.Add(-30*time.Hour))
	queueTestEvent(t, m, r, "older-2", "second", now.Add(-27*time.Hour))
	exec(t, m, `UPDATE alert_deliveries SET attempts=4 WHERE event_id='older-2'`)
	j := mustClaimAt(t, m, now)
	if len(j.rows) != 2 || j.payload.Kind != "digest" {
		t.Fatalf("digest not formed: %+v", j.payload)
	}
	id := j.payload.ID
	count(t, m, `SELECT count(DISTINCT attempts) FROM alert_deliveries`, 1)
	processTestJob(t, m, j, now)
	count(t, m, `SELECT count(DISTINCT attempts) FROM alert_deliveries`, 1)
	count(t, m, `SELECT count(DISTINCT next_attempt_at) FROM alert_deliveries`, 1)
	next := now.Add(retryAfter(j.attempts + 1))
	retry := mustClaimAt(t, m, next)
	if retry.payload.ID != id || len(retry.rows) != 2 {
		t.Fatalf("unchanged batch changed ID or membership: %+v", retry.payload)
	}
	processTestJob(t, m, retry, next)
	exec(t, m, `UPDATE alert_events SET status='resolved',resolved_at=? WHERE id='older-2'`, next.UnixMilli())
	healthy.Store(true)
	next = next.Add(retryAfter(retry.attempts + 1))
	changed := mustClaimAt(t, m, next)
	if changed.payload.ID == id || len(changed.rows) != 2 {
		t.Fatalf("changed content reused ID or lost members: %+v", changed.payload)
	}
	processTestJob(t, m, changed, next)
	allSent(t, m, 2)
	sink.verify(t, 2, 1)
}

func TestTelegramChannel400KeepsDigest(t *testing.T) {
	for _, code := range []int{400, 403} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			m := fixture(t)
			var healthy atomic.Bool
			var digests, singles atomic.Int32
			mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !healthy.Load() {
					w.WriteHeader(code)
					fmt.Fprintf(w, `{"ok":false,"error_code":%d,"description":"Bad Request: chat not found / fixture-private"}`, code)
					return
				}
				var body map[string]string
				_ = json.NewDecoder(r.Body).Decode(&body)
				if strings.Contains(body["text"], "摘要") {
					digests.Add(1)
				} else {
					singles.Add(1)
				}
				fmt.Fprint(w, `{"ok":true}`)
			}))
			defer mock.Close()
			m.sender.telegramBase = mock.URL
			c, _ := create(t, m.createChannel, `{"name":"tg","type":"telegram","telegram":{"chat_id":"42","bot_token":"fixture"}}`)
			r := alertTestRule(t, m, c, "deploy_failed")
			now := time.Now().Truncate(time.Millisecond)
			for i := range 300 {
				key := fmt.Sprintf("telegram-%03d", i)
				queueTestEvent(t, m, r, key, key, now.Add(-25*time.Hour))
			}
			for elapsed := time.Duration(0); elapsed < 2*time.Hour; elapsed += 5 * time.Minute {
				drainAt(t, m, now.Add(elapsed))
			}
			count(t, m, `SELECT count(*) FROM alert_deliveries WHERE force_single=1`, 0)
			if strings.Contains(call(t, m.listChannels, "", "", 200), "fixture-private") {
				t.Fatal("raw Telegram description leaked")
			}
			healthy.Store(true)
			drainAt(t, m, now.Add(9*time.Hour))
			if digests.Load() != 2 || singles.Load() != 0 {
				t.Fatalf("Telegram channel error split backlog: digests=%d singles=%d", digests.Load(), singles.Load())
			}
			allSent(t, m, 300)
		})
	}
	for _, text := range []string{"Bad Request: message is too long", "Bad Request: can't parse entities", "Bad Request: message text is empty"} {
		if !telegramRejectsContent(text) {
			t.Fatalf("missed Telegram content rejection: %s", text)
		}
	}
}

func TestNearExpirySplitsDigestEvenAfterNonContentErrors(t *testing.T) {
	for _, code := range []int{500, 403} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			m := fixture(t)
			m.Settings = fakeSettings{days: 2}
			sink := newReceiptSink(func(n notification) int {
				if n.Kind == "digest" {
					return code
				}
				return 204
			})
			r := alertTestRule(t, m, webhookFixture(t, m, sink.serve), "deploy_failed")
			now := time.Now().Truncate(time.Millisecond)
			for i := range 25 {
				key := fmt.Sprintf("aged-%d", i)
				queueTestEvent(t, m, r, key, key, now.Add(-25*time.Hour))
			}
			for elapsed := time.Duration(0); elapsed < 18*time.Hour; elapsed += time.Hour {
				drainAt(t, m, now.Add(elapsed))
			}
			count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='pending' AND is_digest=1`, 25)
			near := now.Add(18 * time.Hour)
			if err := m.prune(t.Context(), near); err != nil {
				t.Fatal(err)
			}
			count(t, m, `SELECT count(*) FROM alert_deliveries WHERE force_single=1 AND batch_id IS NULL`, 25)
			// Give the provider enough time for both retry pacing and the final split interval.
			for elapsed := time.Duration(0); elapsed < 4*time.Hour; elapsed += time.Minute {
				drainAt(t, m, near.Add(elapsed))
			}
			allSent(t, m, 25)
			sink.verify(t, 25, 25)
		})
	}
}

func TestLateRecoveryAdvancesRetryBeforeExpiry(t *testing.T) {
	m := fixture(t)
	m.Settings = fakeSettings{days: 2}
	var healthy atomic.Bool
	sink := newReceiptSink(func(notification) int {
		if healthy.Load() {
			return 204
		}
		return 403
	})
	r := alertTestRule(t, m, webhookFixture(t, m, sink.serve), "deploy_failed")
	now := time.Now().Truncate(time.Millisecond)
	queueTestEvent(t, m, r, "late", "late", now)
	for elapsed := time.Duration(0); elapsed < 44*time.Hour; elapsed += time.Hour {
		drainAt(t, m, now.Add(elapsed))
	}
	// Standalone blocked by a 6h backoff that crosses the 48h deadline.
	exec(t, m, `UPDATE alert_deliveries SET next_attempt_at=?,is_digest=0,batch_id=NULL WHERE event_id='late'`, now.Add(49*time.Hour).UnixMilli())
	healthy.Store(true)
	at := now.Add(44 * time.Hour)
	if err := m.prune(t.Context(), at); err != nil {
		t.Fatal(err)
	}
	drainAt(t, m, at)
	allSent(t, m, 1)
	sink.verify(t, 1, 1)
}

func TestHealthyChannelRegroupsProbedNodeBurst(t *testing.T) {
	for _, code := range []int{403, 503} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			m := fixture(t)
			var healthy atomic.Bool
			sink := newReceiptSink(func(notification) int {
				if healthy.Load() {
					return 204
				}
				return code
			})
			r := alertTestRule(t, m, webhookFixture(t, m, sink.serve), "node_offline")
			now := time.Now().Truncate(time.Millisecond)
			for i := range 100 {
				key := fmt.Sprintf("nod_burst_%03d", i)
				exec(t, m, `INSERT INTO alert_events(id,rule_id,rule_type,target_type,target_id,status,message,fired_at) VALUES(?,?,'node_offline','node',?,'firing','down',?)`, key, r, key, now.UnixMilli())
				if err := enqueue(t.Context(), m.DB, r, key, "firing", now.UnixMilli()); err != nil {
					t.Fatal(err)
				}
			}
			for minute := 1; minute < 120; minute++ {
				drainAt(t, m, now.Add(time.Duration(minute)*time.Minute))
			}
			healthy.Store(true)
			for minute := 120; minute <= 16*60; minute += 2 {
				drainAt(t, m, now.Add(time.Duration(minute)*time.Minute))
			}
			allSent(t, m, 100)
			sink.verify(t, 100, 15)
		})
	}
}

func TestExplicitInvalidMailAddressOnlyStopsThatRecipient(t *testing.T) {
	for _, delayed := range []bool{false, true} {
		t.Run(fmt.Sprint(delayed), func(t *testing.T) {
			m := fixture(t)
			var first atomic.Bool
			first.Store(delayed)
			var good, dead atomic.Int32
			c := simpleMailFixture(t, m, []string{"good", "gone"}, func(addr string) bool {
				if strings.HasPrefix(addr, "gone@") {
					dead.Add(1)
					return false
				}
				return true
			}, func(_ []string, _ string) string { good.Add(1); return "250 accepted" }, func() string {
				if first.Load() {
					return "450 greylisted"
				}
				return "550 5.1.1 fixture-private user unknown"
			})
			r := alertTestRule(t, m, c, "deploy_failed")
			now := time.Now().Truncate(time.Millisecond)
			queueTestEvent(t, m, r, "mail", "mail", now)
			drainAt(t, m, now)
			first.Store(false)
			drainAt(t, m, now.Add(5*time.Second))
			for elapsed := time.Hour; elapsed < 48*time.Hour; elapsed += 4 * time.Hour {
				drainAt(t, m, now.Add(elapsed))
			}
			allSent(t, m, 1)
			wantDead := int32(1)
			if delayed {
				wantDead = 2
			}
			if good.Load() != 1 || dead.Load() != wantDead {
				t.Fatalf("recipient acceptance mismatch: good=%d invalid attempts=%d", good.Load(), dead.Load())
			}
			body := call(t, m.listChannels, "", "", 200)
			var view struct {
				Items []struct {
					LastError string `json:"last_error"`
				} `json:"items"`
			}
			if err := json.Unmarshal([]byte(body), &view); err != nil || len(view.Items) != 1 {
				t.Fatal("invalid channel view", err)
			}
			diagnostic := view.Items[0].LastError
			if !strings.Contains(diagnostic, "收件地址明确无效") || strings.Contains(diagnostic, "fixture-private") || strings.Contains(diagnostic, "gone@example.com") {
				t.Fatalf("invalid address diagnostic missing or unsafe: %s", diagnostic)
			}
		})
	}
}

func TestConfigFixAndManualTestReleaseIndividualBackoff(t *testing.T) {
	for _, manual := range []bool{false, true} {
		t.Run(fmt.Sprint(manual), func(t *testing.T) {
			m := fixture(t)
			var healthy atomic.Bool
			sink := newReceiptSink(func(notification) int {
				if healthy.Load() {
					return 204
				}
				return 403
			})
			c := webhookFixture(t, m, sink.serve)
			r := alertTestRule(t, m, c, "deploy_failed")
			now := time.Now().Truncate(time.Millisecond)
			queueTestEvent(t, m, r, "blocked", "blocked", now)
			drainAt(t, m, now)
			exec(t, m, `UPDATE alert_deliveries SET next_attempt_at=? WHERE status='pending'`, now.Add(6*time.Hour).UnixMilli())
			healthy.Store(true)
			if manual {
				call(t, m.testChannel, c, "", 204)
			} else {
				call(t, m.updateChannel, c, `{"webhook":{"url":"http://mock.example/"}}`, 200)
			}
			drainAt(t, m, now.Add(time.Minute))
			allSent(t, m, 1)
			sink.mu.Lock()
			defer sink.mu.Unlock()
			if sink.raw["blocked"] != 1 {
				t.Fatal("fixed channel did not immediately deliver queued alert")
			}
		})
	}
}

func TestDeterministicOutageSimulation(t *testing.T) {
	for _, seed := range []int64{3, 5, 8, 20, 21, 22} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			m := fixture(t)
			m.Settings = fakeSettings{days: 7}
			var mode atomic.Int32
			mode.Store(204)
			sink := newReceiptSink(func(notification) int { return int(mode.Load()) })
			r := alertTestRule(t, m, webhookFixture(t, m, sink.serve), "deploy_failed")
			now := time.Now().Truncate(time.Millisecond)
			until, total, messagesBefore := 0, 0, 0
			for step := 0; step < 6*24*6; step++ {
				at := now.Add(time.Duration(step) * 10 * time.Minute)
				if step >= until {
					mode.Store([]int32{204, 403, 503, 404, 429}[rng.Intn(5)])
					until = step + 1 + rng.Intn(70)
				}
				if step >= 5*24*6 {
					mode.Store(204)
				}
				if step < 4*24*6 && rng.Intn(6) == 0 {
					key := fmt.Sprintf("event-%d", step)
					queueTestEvent(t, m, r, key, key, at)
					total++
				}
				if step%101 == 0 {
					sender := m.sender
					if m.subscription != nil {
						m.subscription.Close()
					}
					m = New(m.Deps)
					m.sender = sender
				}
				if step%6 == 0 {
					if err := m.prune(t.Context(), at); err != nil {
						t.Fatal(err)
					}
				}
				if step == 5*24*6 {
					sink.mu.Lock()
					messagesBefore = sink.messages
					sink.mu.Unlock()
				}
				drainAt(t, m, at)
			}
			allSent(t, m, total)
			sink.verify(t, total, total)
			sink.mu.Lock()
			if extra := sink.messages - messagesBefore; extra > 32 {
				t.Errorf("final recovery exceeded bounded message count: %d", extra)
			}
			sink.mu.Unlock()
			simulateSMTPReceipts(t, seed)
		})
	}
}

func simulateSMTPReceipts(t *testing.T, seed int64) {
	rng := rand.New(rand.NewSource(seed + 221))
	m := fixture(t)
	m.Settings = fakeSettings{days: 2}
	var late atomic.Bool
	var mu sync.Mutex
	delivered := map[string]map[string]int{}
	c := simpleMailFixture(t, m, []string{"good", "late"}, func(a string) bool { return strings.HasPrefix(a, "good@") || late.Load() }, func(to []string, text string) string {
		mu.Lock()
		defer mu.Unlock()
		for _, a := range to {
			if delivered[a] == nil {
				delivered[a] = map[string]int{}
			}
			delivered[a][text]++
		}
		return "250 accepted"
	})
	r := alertTestRule(t, m, c, "deploy_failed")
	now := time.Now().Truncate(time.Millisecond)
	total := 0
	for step := 0; step < 90; step++ {
		late.Store(step >= 60 || rng.Intn(4) == 0)
		at := now.Add(time.Duration(step) * time.Minute)
		if step < 30 && step%3 == 0 {
			key := fmt.Sprintf("message-%d", step)
			queueTestEvent(t, m, r, key, key, at)
			total++
		}
		if step%23 == 0 {
			sender := m.sender
			if m.subscription != nil {
				m.subscription.Close()
			}
			m = New(m.Deps)
			m.sender = sender
		}
		drainAt(t, m, at)
	}
	allSent(t, m, total)
	mu.Lock()
	defer mu.Unlock()
	for _, addr := range []string{"good@example.com", "late@example.com"} {
		if len(delivered[addr]) != total {
			t.Fatalf("recipient %s got %d/%d unique messages", addr, len(delivered[addr]), total)
		}
		for _, n := range delivered[addr] {
			if n != 1 {
				t.Fatal("SMTP retried already-accepted mail")
			}
		}
	}
}

// The receiving application deduplicates by ID even if our HTTP response is lost.
type recoveryReceiver struct {
	mu                sync.Mutex
	ids               map[string]bool
	firing, recovered map[string]bool
	messages, batches int
}

func newRecoveryReceiver() *recoveryReceiver {
	return &recoveryReceiver{ids: map[string]bool{}, firing: map[string]bool{}, recovered: map[string]bool{}}
}

func (s *recoveryReceiver) accept(n notification) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ids[n.ID] {
		return
	}
	s.ids[n.ID] = true
	s.messages++
	if len(n.Targets) == 0 {
		s.firing[n.TargetID] = true
		if n.Kind == "resolved" || strings.Contains(n.Message, "已恢复") {
			s.recovered[n.TargetID] = true
		}
		return
	}
	s.batches++
	for _, target := range n.Targets {
		s.firing[target.ID] = true
		if target.Kind == "resolved" || strings.Contains(n.Message, "• "+target.ID+"（曾触发，已恢复") {
			s.recovered[target.ID] = true
		}
	}
}

func resolveTestEvent(t *testing.T, m *Module, rule, key string, at time.Time) {
	t.Helper()
	exec(t, m, `UPDATE alert_events SET status='resolved',resolved_at=? WHERE id=?`, at.UnixMilli(), key)
	if err := enqueue(t.Context(), m.DB, rule, key, "resolved", at.UnixMilli()); err != nil {
		t.Fatal(err)
	}
}

func TestLostResponseThenRecoveryChangesWireID(t *testing.T) {
	m := fixture(t)
	receiver := newRecoveryReceiver()
	var requests atomic.Int32
	c := webhookFixture(t, m, func(w http.ResponseWriter, r *http.Request) {
		var n notification
		if err := json.NewDecoder(r.Body).Decode(&n); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		receiver.accept(n)
		if requests.Add(1) == 1 {
			w.WriteHeader(504)
			return
		}
		w.WriteHeader(204)
	})
	rule := alertTestRule(t, m, c, "deploy_failed")
	now := time.Now().Truncate(time.Millisecond)
	queueTestEvent(t, m, rule, "instance", "deployment failed", now)
	first := mustClaimAt(t, m, now)
	if err := processTestJob(t, m, first, now); err == nil {
		t.Fatal("expected lost response")
	}
	resolveTestEvent(t, m, rule, "instance", now.Add(time.Second))
	at := now.Add(time.Minute)
	retry := mustClaimAt(t, m, at)
	if retry.key != first.key || retry.rows[0].key != first.rows[0].key {
		t.Fatal("recovery changed the internal delivery key")
	}
	processTestJob(t, m, retry, at)
	drainAt(t, m, at)
	receiver.mu.Lock()
	defer receiver.mu.Unlock()
	if !receiver.firing["instance"] || !receiver.recovered["instance"] || receiver.messages != 2 || requests.Load() != 2 || !receiver.ids[first.payload.ID+"_recovered"] {
		t.Fatalf("receiver did not retain both firing and recovery: messages=%d recovered=%v", receiver.messages, receiver.recovered)
	}
}

func TestOnlyOneDeliveryInFlightPerChannel(t *testing.T) {
	m := fixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var requests, active, peak atomic.Int32
	c := webhookFixture(t, m, func(w http.ResponseWriter, r *http.Request) {
		n := active.Add(1)
		defer active.Add(-1)
		for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
		}
		if requests.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
		w.WriteHeader(204)
	})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	rule := alertTestRule(t, m, c, "deploy_failed")
	now := time.Now().Truncate(time.Millisecond)
	for i := range 6 {
		key := fmt.Sprint(i)
		queueTestEvent(t, m, rule, key, key, now)
	}
	first := mustClaimAt(t, m, now)
	done := make(chan *deliveryError, 1)
	go func() { done <- m.deliver(t.Context(), first) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first delivery never started")
	}
	var workers sync.WaitGroup
	for range 4 {
		workers.Go(func() {
			j, err := m.claimAt(t.Context(), now)
			if err != nil {
				t.Error(err)
				return
			}
			if j.key != "" {
				_ = m.deliver(t.Context(), j)
			}
		})
	}
	workers.Wait()
	if n := peak.Load(); n != 1 || requests.Load() != 1 {
		t.Errorf("same-channel peak in flight=%d, requests before releasing first=%d", n, requests.Load())
	}
	releaseOnce.Do(func() { close(release) })
	if err := m.finish(t.Context(), first, now, <-done); err != nil {
		t.Fatal(err)
	}
	drainAt(t, m, now)
	allSent(t, m, 6)
}

func TestInvalidMailboxEnhancedStatus(t *testing.T) {
	for _, suffix := range []string{"1", "2", "3", "6", "10", "0", "4", "5", "7", "8", "9", "11", "01"} {
		want := suffix == "1" || suffix == "2" || suffix == "3" || suffix == "6" || suffix == "10"
		if got := invalidMailbox("5.1." + suffix + " mailbox status"); got != want {
			t.Errorf("5.1.%s: invalid mailbox=%v; want %v", suffix, got, want)
		}
	}
}

func TestMixedOutagesWithRecoveries(t *testing.T) {
	for _, seed := range []int64{5, 21, 43} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			m := fixture(t)
			sink := newRecoveryReceiver()
			var mode, lost atomic.Int32
			c := webhookFixture(t, m, func(w http.ResponseWriter, r *http.Request) {
				var n notification
				if err := json.NewDecoder(r.Body).Decode(&n); err != nil {
					t.Error(err)
					w.WriteHeader(400)
					return
				}
				code := int(mode.Load())
				if code == 204 || code == 504 {
					sink.accept(n)
				}
				if code == 504 {
					lost.Add(1)
				}
				if code == 429 {
					w.Header().Set("Retry-After", "300")
				}
				w.WriteHeader(code)
			})
			rules := []string{alertTestRule(t, m, c, "node_offline"), alertTestRule(t, m, c, "deploy_failed")}
			type event struct{ rule, key string }
			due := map[int][]event{}
			wantFiring, wantRecovered := map[string]bool{}, map[string]bool{}
			start := time.Now().Truncate(time.Millisecond)
			until := 0
			for step := range 200 {
				at := start.Add(time.Duration(step) * 5 * time.Minute)
				if step >= until {
					mode.Store([]int32{204, 403, 503, 429, 504}[rng.Intn(5)])
					until = step + 1 + rng.Intn(9)
				}
				if step >= 140 {
					mode.Store(204)
				}
				if step == 0 {
					mode.Store(504)
				} // accept the first burst, but lose its acknowledgements
				if step == 1 {
					mode.Store(204)
				}
				if step == 0 || step < 120 && rng.Intn(6) == 0 {
					for i := range 4 {
						key := fmt.Sprintf("n%d-%d", step, i)
						typ := i / 2 // two node notifications and two deployment alerts per burst
						rule := rules[typ]
						queueTestEvent(t, m, rule, key, "fault", at)
						if typ == 0 {
							exec(t, m, `UPDATE alert_events SET rule_type='node_offline',target_type='node' WHERE id=?`, key)
						}
						wantFiring[key] = true
						if step == 0 || rng.Intn(3) != 0 {
							recoveryStep := step + 1
							if step != 0 {
								recoveryStep += rng.Intn(8)
							}
							due[recoveryStep] = append(due[recoveryStep], event{rule, key})
							wantRecovered[key] = true
						}
					}
				}
				for _, e := range due[step] {
					resolveTestEvent(t, m, e.rule, e.key, at)
				}
				drainAt(t, m, at.Add(5*time.Second))
			}
			count(t, m, `SELECT count(*) FROM alert_deliveries WHERE status='pending'`, 0)
			sink.mu.Lock()
			defer sink.mu.Unlock()
			for key := range wantFiring {
				if !sink.firing[key] {
					t.Errorf("receiver never got notification for %s", key)
				}
			}
			for key := range wantRecovered {
				if !sink.recovered[key] {
					t.Errorf("receiver never got recovery for %s", key)
				}
			}
			if sink.batches == 0 || lost.Load() == 0 {
				t.Fatal("simulation did not exercise batching and lost responses")
			}
		})
	}
}
