package frplog

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

func fixture(t *testing.T) (*Service, string, Resolver) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "frp.log")
	resolve := func(_ context.Context, id string) (Source, error) {
		if id != "ins_test" {
			return Source{}, &protocol.Error{Code: protocol.ErrInstanceNotFound}
		}
		return Source{Path: path, Secrets: []string{"literal-XYZ"}}, nil
	}
	return New(resolve), path, resolve
}
func put(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}
func appendTo(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteString(text); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
}
func query(t *testing.T, s *Service, limit int, cursor, level, q string) protocol.LogsResult {
	t.Helper()
	got, err := s.Query(t.Context(), protocol.LogsQuery{InstanceID: "ins_test", Limit: limit, Cursor: cursor, Level: level, Contains: q})
	if err != nil {
		t.Fatal(err)
	}
	return got
}
func ids(lines []protocol.LogLine) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = l.ID
	}
	return out
}

func TestPaginationAndCredentials(t *testing.T) {
	s, path, _ := fixture(t)
	put(t, path, "orphan\n2026-01-01 12:34:56.123 [W] Warning\nstack CoNtInUeD\n2026/01/01 12:35:56 [E] err\n\x1b[31mAuthorization: Bearer private-value\x1b[0m\nconnected literal-\x1b[0mXYZ\nplain-\xff\n"+strings.Repeat("s", 4094)+"super-secret\npartial")
	result := query(t, s, 100, "", "", "")
	if len(result.Lines) != 8 {
		t.Fatalf("%d: %+v", len(result.Lines), result.Lines)
	}
	if result.Lines[0].Level != "" || result.Lines[1].Time == nil || result.Lines[2].Level != "warn" || result.Lines[6].Level != "error" || !utf8.ValidString(result.Lines[6].Text) {
		t.Fatalf("metadata: %+v", result.Lines)
	}
	for _, i := range []int{4, 5, 7} {
		if !strings.Contains(result.Lines[i].Text, "REDACTED") {
			t.Fatalf("line %d not redacted", i)
		}
	}
	for _, l := range result.Lines {
		if strings.ContainsAny(l.Text, "\x1b") || strings.Contains(l.Text, "private-value") || strings.Contains(l.Text, "literal-XYZ") || strings.Contains(l.Text, "super-secret") {
			t.Fatalf("credential or escape retained in line %s", l.ID)
		}
	}
	filtered := query(t, s, 10, "", "warn", "cOnTiNued")
	if len(filtered.Lines) != 1 || filtered.Lines[0].ID != result.Lines[2].ID {
		t.Fatal(filtered)
	}
	if got := query(t, s, 10, "", "error", "continued"); len(got.Lines) != 0 {
		t.Fatal(got)
	}
	var paged []protocol.LogLine
	for c := ""; ; {
		p := query(t, s, 3, c, "", "")
		paged = append(p.Lines, paged...)
		if p.NextCursor == "" {
			break
		}
		c = p.NextCursor
	}
	if !reflect.DeepEqual(result.Lines, paged) {
		t.Fatalf("pagination changed: %v vs %v", ids(result.Lines), ids(paged))
	}
	appendTo(t, path, " suffix\n")
	newest := query(t, s, 2, "", "", "")
	if len(newest.Lines) != 2 || newest.Lines[1].Text != "partial suffix" || newest.Lines[0].ID != result.Lines[7].ID {
		t.Fatal(newest)
	}
}

func TestGenerationsAcrossRestart(t *testing.T) {
	s, path, resolve := fixture(t)
	put(t, path, "one\ntwo\nthree\n")
	p := query(t, s, 2, "", "", "")
	original := query(t, s, 10, "", "", "")
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	put(t, path, "four\nfive\n")
	s = New(resolve)
	all := query(t, s, 10, "", "", "")
	if len(all.Lines) != 5 || !slices.Equal(ids(original.Lines), ids(all.Lines[:3])) {
		t.Fatal(ids(all.Lines))
	}
	earlier := query(t, s, 5, p.NextCursor, "", "")
	if len(earlier.Lines) != 1 || earlier.Lines[0].ID != original.Lines[0].ID {
		t.Fatal(earlier)
	}
	// Capture copy-truncate, then truncate the live inode again without an archive.
	put(t, path+".2", "four\nfive\n")
	if copying := query(t, s, 10, "", "", ""); !slices.Equal(ids(copying.Lines), ids(all.Lines)) {
		t.Fatal("copied archive listed before truncate")
	}

	put(t, path, "six\n")
	all2 := query(t, New(resolve), 10, "", "", "")
	if len(all2.Lines) != 6 || !slices.Equal(ids(all.Lines), ids(all2.Lines[:5])) {
		t.Fatalf("copy truncate: %v", all2.Lines)
	}
	put(t, path, "replacement\n") // larger than outgoing file, but changes the sampled prefix
	after := query(t, s, 1, "", "", "")
	if len(after.Lines) != 1 || after.Lines[0].ID == all2.Lines[5].ID {
		t.Fatal(after)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	put(t, path, "reborn\n")
	reborn := query(t, New(resolve), 1, "", "", "")
	if len(reborn.Lines) != 1 || reborn.Lines[0].ID == after.Lines[0].ID || reborn.Lines[0].Text != "reborn" {
		t.Fatal(reborn)
	}
}

func closeOnCleanup(t *testing.T, s *Service, id string) {
	t.Helper()
	s.mu.Lock()
	l := s.subs[id]
	s.mu.Unlock()
	if l == nil {
		t.Fatal("missing live subscription")
	}
	t.Cleanup(func() {
		s.Unsubscribe(id)
		select {
		case <-l.done:
		case <-time.After(2 * time.Second):
			t.Error("live reader did not stop")
		}
	})
}

func TestLiveBarrierPartialAndRate(t *testing.T) {
	s, path, _ := fixture(t)
	s.poll = 5 * time.Millisecond
	put(t, path, "2026-01-01 03:00:00 [I] historical\nliteral-")
	out := make(chan protocol.LogChunk, 100)
	ack, err := s.Prepare(t.Context(), protocol.LogsSubscribe{InstanceID: "ins_test", SubscriptionID: "sub_one"}, func(ctx context.Context, c protocol.LogChunk) error {
		select {
		case out <- c:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	closeOnCleanup(t, s, "sub_one")
	appendTo(t, path, "XYZ\nnew line\n")
	select {
	case <-out:
		t.Fatal("chunk preceded successful result")
	case <-time.After(40 * time.Millisecond):
	}
	ack(true)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var liveLines []protocol.LogLine
	for len(liveLines) < 2 {
		select {
		case c := <-out:
			liveLines = append(liveLines, c.Lines...)
		case <-ctx.Done():
			t.Fatal("tail not delivered")
		}
	}
	hist := query(t, s, 2, "", "", "")
	if !reflect.DeepEqual(liveLines, hist.Lines) || liveLines[0].Text != "[REDACTED]" || liveLines[0].Level != "info" {
		t.Fatalf("tail != history: %v vs %v", liveLines, hist.Lines)
	}
	var text strings.Builder
	for i := 0; i < 650; i++ {
		fmt.Fprintf(&text, "line-%d\n", i)
	}
	appendTo(t, path, text.String())
	sent, dropped := 0, 0
	for sent+dropped < 650 {
		select {
		case c := <-out:
			sent += len(c.Lines)
			dropped += c.Dropped
		case <-ctx.Done():
			t.Fatalf("tail count %d + %d", sent, dropped)
		}
	}
	if sent < 198 || sent > 200 || sent+dropped != 650 {
		t.Fatalf("rolling rate sent=%d dropped=%d", sent, dropped)
	}
	s.Unsubscribe("sub_one")
	// The lifetime is also bound to O1 context cancellation; cleanup releases the slot.
	l := &live{}
	now := time.Now()
	for i := 0; i < rate; i++ {
		if !l.allow(now) {
			t.Fatal(i)
		}
	}
	if l.allow(now.Add(time.Second-time.Nanosecond)) || !l.allow(now.Add(time.Second)) {
		t.Fatal("rolling window")
	}
}

func TestLiveRotationUsesHistoryIDs(t *testing.T) {
	s, path, _ := fixture(t)
	s.poll = 8 * time.Millisecond
	put(t, path, "2026-01-01 03:00:00 [W] old\n")
	out := make(chan protocol.LogChunk, 8)
	ack, err := s.Prepare(t.Context(), protocol.LogsSubscribe{InstanceID: "ins_test", SubscriptionID: "sub_roll"}, func(ctx context.Context, c protocol.LogChunk) error {
		select {
		case out <- c:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	closeOnCleanup(t, s, "sub_roll")
	appendTo(t, path, "before rotate\n")
	if err = os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	put(t, path, "after rotate\n")
	ack(true)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var got []protocol.LogLine
	for len(got) < 2 {
		select {
		case c := <-out:
			got = append(got, c.Lines...)
		case <-ctx.Done():
			t.Fatalf("lost rotation output: %v", got)
		}
	}
	history := query(t, s, 2, "", "", "")
	if !reflect.DeepEqual(got, history.Lines) || got[0].Text != "before rotate" || got[1].Text != "after rotate" || got[1].Level != "warn" {
		t.Fatalf("rotated tail=%v history=%v", got, history.Lines)
	}
}
