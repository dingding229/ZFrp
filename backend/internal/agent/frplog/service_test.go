package frplog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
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
	if err := os.Rename(path, filepath.Join(filepath.Dir(path), "frp.20260102-000000.log")); err != nil {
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
	put(t, filepath.Join(filepath.Dir(path), "frp.20260103-000000.log"), "four\nfive\n")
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
	ack, err := s.Prepare(t.Context(), protocol.LogsSubscribe{InstanceID: "ins_test", SubscriptionID: "sub_one"}, func(ctx context.Context, typ protocol.Type, payload any) error {
		c := payload.(protocol.LogChunk)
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
	ack, err := s.Prepare(t.Context(), protocol.LogsSubscribe{InstanceID: "ins_test", SubscriptionID: "sub_roll"}, func(ctx context.Context, typ protocol.Type, payload any) error {
		c := payload.(protocol.LogChunk)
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
	if err = os.Rename(path, filepath.Join(filepath.Dir(path), "frp.20260102-000000.log")); err != nil {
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

func TestRotationNamesOverrideMtime(t *testing.T) {
	s, path, _ := fixture(t)
	put(t, path, "active\n")
	first := query(t, s, 1, "", "", "").Lines[0]
	a := filepath.Join(filepath.Dir(path), "frp.20260102-000000.log")
	b := filepath.Join(filepath.Dir(path), "frp.20260103-000000.log")
	put(t, a, "first\n")
	put(t, b, "second\n")
	put(t, filepath.Join(filepath.Dir(path), "frp.20260231-000000.log"), "invalid calendar date\n")
	if err := os.Chtimes(b, time.Unix(1, 0), time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	all := query(t, s, 5, "", "", "").Lines
	if len(all) != 3 || all[0].Text != "first" || all[1].Text != "second" || all[2].ID != first.ID {
		t.Fatal(all)
	}
	p := query(t, s, 1, "", "", "")
	if older := query(t, s, 2, p.NextCursor, "", ""); len(older.Lines) != 2 || older.Lines[0].ID != all[0].ID {
		t.Fatal(older)
	}
}

func TestReverseBudgetAndEmptyFilteredPage(t *testing.T) {
	s, path, _ := fixture(t)
	// A complete oversize line spans multiple byte-budgeted calls. The old
	// matching row is before it and the latest row takes only one ReadAt block.
	put(t, path, "wanted\n"+strings.Repeat("x", 2*historyScanBytes)+"\nlast\n")
	snap, err := s.snapshot(t.Context(), Source{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer snap.close()
	b := &scanBudget{ctx: t.Context(), left: historyScanBytes, deadline: time.Now().Add(time.Second)}
	r := backwards(snap.files, position{^uint64(0), 0}, 0, b)
	row, err := r.next()
	if err != nil || string(row.raw) != "last" || historyScanBytes-b.left != reverseBlock {
		t.Fatal(row, err, b.left)
	}
	before := ""
	blanks := 0
	for i := 0; i < 8; i++ {
		p := query(t, s, 2, before, "", "wanted")
		if len(p.Lines) > 0 {
			if p.Lines[0].Text != "wanted" || blanks == 0 || p.NextCursor != "" {
				t.Fatal(p, blanks)
			}
			break
		}
		if p.NextCursor == "" || p.NextCursor == before || i == 7 {
			t.Fatal("no forward cursor progress", p.NextCursor, before)
		}
		before = p.NextCursor
		blanks++
	}
	p := query(t, s, 1, "", "", "")
	var lines []protocol.LogLine
	for i := 0; i < 8 && p.NextCursor != ""; i++ {
		p = query(t, s, 1, p.NextCursor, "", "")
		lines = append(lines, p.Lines...)
	}
	if len(lines) != 2 || lines[0].Text != oversized || lines[1].Text != "wanted" {
		t.Fatal(lines)
	}
}

func TestQueryCancelDoesNotBlockAnotherInstance(t *testing.T) {
	_, first, _ := fixture(t)
	second := filepath.Join(t.TempDir(), "frp.log")
	put(t, first, "first\n")
	put(t, second, "second\n")
	s := New(func(_ context.Context, id string) (Source, error) {
		if id == "first" {
			return Source{Path: first}, nil
		}
		return Source{Path: second}, nil
	})
	blocked := &fileState{gate: make(chan struct{}, 1)}
	blocked.gate <- struct{}{}
	s.files.Store(filepath.Dir(first), blocked)
	ctx, cancel := context.WithCancel(t.Context())
	results := make(chan error, 1)
	go func() { _, err := s.Query(ctx, protocol.LogsQuery{InstanceID: "first", Limit: 1}); results <- err }()
	page, err := s.Query(t.Context(), protocol.LogsQuery{InstanceID: "second", Limit: 1})
	if err != nil || len(page.Lines) != 1 || page.Lines[0].Text != "second" {
		t.Fatal(page, err)
	}
	cancel()
	select {
	case e := <-results:
		if e != context.Canceled {
			t.Fatal(e)
		}
	case <-time.After(time.Second):
		t.Fatal("query ignored cancellation")
	}
}

func TestLiveAndHistoryRedactSameValues(t *testing.T) {
	_, path, _ := fixture(t)
	s := New(func(context.Context, string) (Source, error) {
		return Source{Path: path, Secrets: []string{`a"b&c`, "xy"}}, nil
	})
	s.poll = 5 * time.Millisecond
	put(t, path, "2026-01-01 13:00:00 [W] prefix\n")
	out := make(chan protocol.LogChunk, 16)
	ack, err := s.Prepare(t.Context(), protocol.LogsSubscribe{InstanceID: "ins_test", SubscriptionID: "redact"}, func(ctx context.Context, typ protocol.Type, v any) error {
		select {
		case out <- v.(protocol.LogChunk):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	closeOnCleanup(t, s, "redact")
	ack(true)
	rows := []string{
		`cause {\"secretKey\":\"hide-one\"}`,
		`cause {\"accessToken\":\"hide-two\"} {\"refresh_token\":\"hide-three\"}`,
		`token2=hide-four; access_token hide-five`,
		`serialized a\"b\u0026c and URL a%22b%26c`,
		`ordinary error xy retained`,
		`"token":`,
		`  "hide-six", "reason": "visible"`,
		`-----BEGIN PRIVATE KEY-----`,
		`hide-seven`,
		`-----END PRIVATE KEY-----`,
		`error token in login doesn't match token from configuration`,
	}
	appendTo(t, path, strings.Join(rows, "\n")+"\n")
	var liveRows []protocol.LogLine
	timeout := time.After(3 * time.Second)
	for len(liveRows) < len(rows) {
		select {
		case x := <-out:
			liveRows = append(liveRows, x.Lines...)
		case <-timeout:
			t.Fatal("tail stalled")
		}
	}
	history := query(t, s, len(rows), "", "", "")
	if !reflect.DeepEqual(history.Lines, liveRows) {
		t.Fatal(history.Lines, liveRows)
	}
	for _, r := range liveRows {
		for _, v := range []string{"hide-", `a\"b\u0026c`, "a%22b%26c", "xy"} {
			if strings.Contains(r.Text, v) {
				t.Fatal("unredacted test value", r.Text)
			}
		}
	}
	if liveRows[4].Text != "ordinary error [REDACTED] retained" || !strings.Contains(liveRows[6].Text, `"reason": "visible"`) || liveRows[10].Text != rows[10] {
		t.Fatal(liveRows)
	}
	// Start exactly after a key on an existing log, then compare the next value.
	appendTo(t, path, "password:\n")
	second := make(chan protocol.LogChunk, 4)
	ack2, err := s.Prepare(t.Context(), protocol.LogsSubscribe{InstanceID: "ins_test", SubscriptionID: "second"}, func(ctx context.Context, _ protocol.Type, v any) error {
		select {
		case second <- v.(protocol.LogChunk):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	closeOnCleanup(t, s, "second")
	ack2(true)
	appendTo(t, path, "hidden-after-prepare\n")
	select {
	case c := <-second:
		hist := query(t, s, 1, "", "", "")
		if !reflect.DeepEqual(c.Lines, hist.Lines) || strings.Contains(c.Lines[0].Text, "hidden") {
			t.Fatal(c, hist)
		}
	case <-timeout:
		t.Fatal("second reader stalled")
	}
}

func TestLiveRetriesWritesAndReadsAndReportsTerminalFailure(t *testing.T) {
	_, path, _ := fixture(t)
	put(t, path, "start\n")
	var readFails atomic.Bool
	failedRead := make(chan struct{}, 1)
	s := New(func(context.Context, string) (Source, error) {
		if readFails.Load() {
			select {
			case failedRead <- struct{}{}:
			default:
			}
			return Source{}, errors.New("simulated read error")
		}
		return Source{Path: path}, nil
	})
	s.poll = 5 * time.Millisecond
	s.readFailureLimit = 150 * time.Millisecond
	out := make(chan any, 16)
	didFailWrite := make(chan struct{}, 1)
	failNext := true
	ack, err := s.Prepare(t.Context(), protocol.LogsSubscribe{InstanceID: "ins_test", SubscriptionID: "retry"}, func(ctx context.Context, _ protocol.Type, p any) error {
		if chunk, ok := p.(protocol.LogChunk); ok && failNext && len(chunk.Lines) > 0 {
			failNext = false
			didFailWrite <- struct{}{}
			return context.DeadlineExceeded
		}
		select {
		case out <- p:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	closeOnCleanup(t, s, "retry")
	ack(true)
	appendTo(t, path, "dropped write\n")
	timeout := time.After(3 * time.Second)
	select {
	case <-didFailWrite:
	case <-timeout:
		t.Fatal("write was never attempted")
	}
	appendTo(t, path, "after timeout\n")
	loss := 0
	waitFor := func(text string) {
		t.Helper()
		for {
			select {
			case value := <-out:
				c, ok := value.(protocol.LogChunk)
				if !ok {
					t.Fatalf("premature end: %+v", value)
				}
				loss += c.Dropped
				for _, line := range c.Lines {
					if line.Text == text {
						return
					}
				}
			case <-timeout:
				t.Fatal("missing line", text)
			}
		}
	}
	waitFor("after timeout")
	if loss != 1 {
		t.Fatal("want exactly one lost write, got", loss)
	}
	readFails.Store(true)
	select {
	case <-failedRead:
	case <-timeout:
		t.Fatal("read was never attempted")
	}
	appendTo(t, path, "after read failure\n")
	readFails.Store(false)
	waitFor("after read failure")
	if loss < 2 {
		t.Fatal("read failure was not signaled")
	}
	readFails.Store(true)
	for {
		select {
		case v := <-out:
			if end, ok := v.(protocol.LogsEnded); ok {
				if end.SubscriptionID != "retry" || end.Code != protocol.LogsReadFailed {
					t.Fatal(end)
				}
				return
			}
		case <-timeout:
			t.Fatal("terminal error not delivered")
		}
	}
}

func TestCorruptIndexPreservedAndRebuilt(t *testing.T) {
	s, path, resolve := fixture(t)
	put(t, path, "one\n")
	before := query(t, s, 1, "", "", "").Lines[0].ID
	indexPath := filepath.Join(filepath.Dir(path), indexName)
	put(t, indexPath, "{ broken metadata")
	rebuilt := query(t, New(resolve), 1, "", "", "")
	if len(rebuilt.Lines) != 1 || rebuilt.Lines[0].ID == before {
		t.Fatal(rebuilt)
	}
	backup, err := filepath.Glob(indexPath + ".corrupt-*")
	if err != nil || len(backup) != 1 {
		t.Fatal(backup, err)
	}
	if b, err := os.ReadFile(backup[0]); err != nil || string(b) != "{ broken metadata" {
		t.Fatal(string(b), err)
	}
}
