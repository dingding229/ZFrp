package auth

import (
	"context"
	"database/sql"
	"sync"
)

const maxTrackedSources = 4096

type throttleState struct {
	mu              sync.Mutex
	sources         map[string]struct{}
	omitted, denied uint64
	truncated       bool
}

func (s *throttleState) note(ip string, denied bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if denied {
		s.denied++
	} else {
		s.omitted++
	}
	s.addSource(ip)
}

// 调用者须持有 mu。流量极大时仍精确记录总数，仅不同来源数量变为下界。
func (s *throttleState) addSource(ip string) {
	if s.sources == nil {
		s.sources = make(map[string]struct{})
	}
	if len(s.sources) < maxTrackedSources {
		s.sources[ip] = struct{}{}
	} else if _, known := s.sources[ip]; !known {
		s.truncated = true
	}
}

func (m *Module) flushThrottle(ctx context.Context) error {
	s := &m.throttle
	s.mu.Lock()
	omitted, denied, sources, truncated := s.omitted, s.denied, s.sources, s.truncated
	s.omitted, s.denied, s.sources, s.truncated = 0, 0, nil, false
	s.mu.Unlock()
	if omitted == 0 && denied == 0 {
		return nil
	}
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		return m.Record(ctx, tx, AuditEntry{Actor: "system", Action: "auth.failure_summary", Failed: true, Detail: map[string]any{
			"omitted_failures": omitted, "rate_limited_attempts": denied, "source_count": len(sources), "sources_truncated": truncated,
		}})
	})
	if err != nil {
		s.mu.Lock()
		s.omitted += omitted
		s.denied += denied
		for ip := range sources {
			s.addSource(ip)
		}
		s.truncated = s.truncated || truncated
		s.mu.Unlock()
	}
	return err
}
