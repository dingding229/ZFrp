package main

import (
	"strings"
	"testing"
	"time"

	p "github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

func TestSubscriptionHealthRejectsOneStreamThatNeverReconnects(t *testing.T) {
	start := time.Unix(10_000, 0)
	subs := make([]logSubscription, 5)
	for i := range subs {
		s := &subs[i]
		s.started, s.offlineSince = start, start
		s.setOnline(start, true)
		s.observe(start, []p.LogLine{sampleLine("logs", start.Unix())})
	}
	subs[2].setOnline(start.Add(time.Second), false)
	for i := 1; i <= 4; i++ {
		at := start.Add(time.Duration(i) * time.Minute)
		rows := make([]logHealth, len(subs))
		for j := range subs {
			if j != 2 {
				subs[j].observe(at, []p.LogLine{sampleLine("logs", at.Unix())})
			}
			rows[j] = subs[j].snapshot(at, j+1)
		}
		if rows[2].Online || !rows[2].OfflineExceeded || rows[2].LastNewLogAt == nil || !rows[2].LastNewLogAt.Equal(start) {
			t.Fatalf("failed stream marked healthy: %+v", rows[2])
		}
		reasons := logHealthFailures(rows)
		if len(reasons) == 0 {
			t.Fatal("other healthy subscriptions masked the failed one")
		}
		for _, r := range reasons {
			if !strings.Contains(r, "subscription 3 ") {
				t.Fatalf("wrong stream failed: %s", r)
			}
		}
	}
}

func TestSubscriptionHealthRejectsSilenceAndReplayAcrossReconnect(t *testing.T) {
	start := time.Unix(10_000, 0)
	s := logSubscription{started: start, offlineSince: start}
	line := sampleLine("logs", start.Unix())
	s.setOnline(start, true)
	s.observe(start, []p.LogLine{line})
	s.observe(start.Add(40*time.Second), nil) // Empty coverage notification.
	s.setOnline(start.Add(50*time.Second), false)
	s.setOnline(start.Add(55*time.Second), true)
	s.observe(start.Add(60*time.Second), []p.LogLine{line})
	h := s.snapshot(start.Add(logSilenceLimit), 1)
	if !h.Online || h.OfflineExceeded || !h.SilentExceeded || h.LastNewLogAt == nil || !h.LastNewLogAt.Equal(start) {
		t.Fatalf("silence misclassified: %+v", h)
	}
	if got := logHealthFailures([]logHealth{h}); len(got) != 1 || !strings.Contains(got[0], "without new logs") {
		t.Fatalf("wrong result: %v", got)
	}
	now := start.Add(91 * time.Second)
	s.observe(now, []p.LogLine{sampleLine("logs", now.Unix())})
	if !s.snapshot(now, 1).SilentExceeded {
		t.Fatal("later progress erased the missed deadline")
	}
}

func TestSubscriptionHealthDistinguishesShortReconnectAndHiddenOutage(t *testing.T) {
	start := time.Unix(10_000, 0)
	for _, tc := range []struct {
		name   string
		outage time.Duration
		want   bool
	}{
		{"brief outage", 5 * time.Second, false}, {"late recovery before next sample", 30 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := logSubscription{started: start, offlineSince: start}
			s.setOnline(start, true)
			s.observe(start, []p.LogLine{sampleLine("logs", start.Unix())})
			s.setOnline(start.Add(time.Second), false)
			recovered := start.Add(time.Second + tc.outage)
			s.setOnline(recovered, true)
			s.observe(recovered, []p.LogLine{sampleLine("logs", recovered.Unix())})
			h := s.snapshot(start.Add(time.Minute), 1)
			if !h.Online || h.SilentExceeded || h.OfflineExceeded != tc.want || h.LastNewLogAt == nil || !h.LastNewLogAt.Equal(recovered) {
				t.Fatalf("unexpected health: %+v", h)
			}
			if failed := len(logHealthFailures([]logHealth{h})) > 0; failed != tc.want {
				t.Fatalf("failed=%v, want %v", failed, tc.want)
			}
		})
	}
}
