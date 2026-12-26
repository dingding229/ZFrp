package main

import (
	"fmt"
	"sync"
	"time"

	p "github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

const (
	logOfflineLimit = 30 * time.Second
	logSilenceLimit = 90 * time.Second
)

type logSubscription struct {
	mu                              sync.Mutex
	started, offlineSince, lastNew  time.Time
	lastPosition                    string
	offlineExceeded, silentExceeded bool
}

type logHealth struct {
	Subscription    int        `json:"subscription"`
	Online          bool       `json:"online"`
	LastNewLogAt    *time.Time `json:"last_new_log_at"`
	OfflineSince    *time.Time `json:"offline_since"`
	OfflineExceeded bool       `json:"offline_limit_exceeded"`
	SilentExceeded  bool       `json:"silence_limit_exceeded"`
}

// Check before a transition can hide the preceding interval, even when a
// stream recovers between two report samples. Failures are sticky per run.
func (s *logSubscription) check(now time.Time) {
	if !s.offlineSince.IsZero() && now.Sub(s.offlineSince) >= logOfflineLimit {
		s.offlineExceeded = true
	}
	since := s.lastNew
	if since.IsZero() {
		since = s.started
	}
	if now.Sub(since) >= logSilenceLimit {
		s.silentExceeded = true
	}
}

func (s *logSubscription) setOnline(now time.Time, online bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.check(now)
	if online {
		s.offlineSince = time.Time{}
	} else if s.offlineSince.IsZero() {
		s.offlineSince = now
	}
}

func (s *logSubscription) observe(now time.Time, lines []p.LogLine) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.check(now)
	if !s.offlineSince.IsZero() {
		return
	}
	for _, line := range lines {
		// This workload subscribes only to simulator logs, whose fixed-width
		// positions increase with the tick and remain stable across reconnects.
		if len(line.Pos) == 32 && line.ID != "" && line.Pos > s.lastPosition {
			s.lastPosition = line.Pos
			s.lastNew = now
		}
	}
}

func (s *logSubscription) snapshot(now time.Time, id int) logHealth {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.check(now)
	h := logHealth{Subscription: id, Online: s.offlineSince.IsZero(), OfflineExceeded: s.offlineExceeded, SilentExceeded: s.silentExceeded}
	if !s.lastNew.IsZero() {
		at := s.lastNew
		h.LastNewLogAt = &at
	}
	if !h.Online {
		since := s.offlineSince
		h.OfflineSince = &since
	}
	return h
}

func logHealthFailures(rows []logHealth) []string {
	var reasons []string
	for _, r := range rows {
		if r.OfflineExceeded {
			reasons = append(reasons, fmt.Sprintf("log subscription %d offline for at least %s", r.Subscription, logOfflineLimit))
		}
		if r.SilentExceeded {
			reasons = append(reasons, fmt.Sprintf("log subscription %d without new logs for at least %s", r.Subscription, logSilenceLimit))
		}
		if r.LastNewLogAt == nil {
			reasons = append(reasons, fmt.Sprintf("log subscription %d never received a new log", r.Subscription))
		}
	}
	return reasons
}
