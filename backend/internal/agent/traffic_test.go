package agent

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

func TestPersistDisabledTrafficEventRetriesAndStopsOnSuccess(t *testing.T) {
	c := &trafficComponent{log: slog.New(slog.DiscardHandler)}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	const interval = 20 * time.Millisecond
	var last time.Time
	var first protocol.Event
	var attempts int
	c.persistDisabled(ctx, func(e protocol.Event) error {
		now := time.Now()
		attempts++
		if attempts == 1 {
			first = e
		} else if now.Sub(last) < interval || !e.OccurredAt.Equal(first.OccurredAt) || e.Type != first.Type {
			t.Fatal("retry was not paced or changed the event")
		}
		last = now
		if attempts < 3 {
			return errors.New("temporary outbox write failure")
		}
		return nil
	}, interval)
	if attempts != 3 || first.Type != "stats.collection_disabled" {
		t.Fatalf("unexpected notification result: attempts=%d, type=%s", attempts, first.Type)
	}
}
