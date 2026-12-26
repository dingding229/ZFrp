package frplog

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

// Derive expected order and text from the actual files (not from cursors or
// positions reported by either endpoint).
func fileLines(t *testing.T, paths []string) []string {
	t.Helper()
	var out []string
	for _, path := range paths {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		rows := strings.Split(string(b), "\n")
		out = append(out, rows[:len(rows)-1]...)
	}
	return out
}
func verifyPositionPage(t *testing.T, p protocol.LogsResult, model []protocol.LogLine, match func(protocol.LogLine) bool) {
	t.Helper()
	if p.PosEpoch == "" || p.Covered == nil || len(p.Covered.Start) != 32 || len(p.Covered.End) != 32 || p.Covered.Start > p.Covered.End {
		t.Fatal("invalid coverage", p.Covered)
	}
	var expected []string
	for _, row := range model {
		if p.Covered.Start <= row.Pos && row.Pos < p.Covered.End && match(row) {
			expected = append(expected, row.ID)
		}
	}
	var got []string
	for _, row := range p.Lines {
		got = append(got, row.ID)
	}
	if !slices.Equal(got, expected) {
		t.Fatal("coverage differs from file oracle", p.Covered, got, expected)
	}
}

func TestPositionOracleRandomAppendRotationRestartAndPagedFilters(t *testing.T) {
	s, path, resolve := fixture(t)
	s.poll = 5 * time.Millisecond
	put(t, path, "")
	live := testLogTail(t, s, "position-oracle")
	rand := rand.New(rand.NewSource(915))
	var paths []string
	var fromLive []protocol.LogLine
	var blocks []protocol.LogChunk
	var epoch, endpoint string
	tick := time.After(5 * time.Second)
	for batch := 0; batch < 8; batch++ {
		if batch == 2 || batch == 5 {
			r := filepath.Join(filepath.Dir(path), fmt.Sprintf("frp.202601%02d-000000.log", batch))
			if err := os.Rename(path, r); err != nil {
				t.Fatal(err)
			}
			paths = append(paths, r)
			put(t, path, "")
		}
		var body strings.Builder
		n := 17 + rand.Intn(6)
		for i := 0; i < n; i++ {
			level := []string{"I", "W", "E"}[rand.Intn(3)]
			kind := []string{" zebra ", " coral "}[rand.Intn(2)]
			fmt.Fprintf(&body, "2026-01-01 01:00:00 [%s] row-%02d-%02d%s%s\n", level, batch, i, kind, strings.Repeat("x", rand.Intn(1450)))
		}
		text := body.String()
		cut := 1 + rand.Intn(len(text)-1)
		appendTo(t, path, text[:cut])
		appendTo(t, path, text[cut:])
		stop := len(fromLive) + n
		for len(fromLive) < stop {
			select {
			case c := <-live:
				if c.Dropped != 0 || c.Covered == nil || len(c.Lines) == 0 {
					t.Fatal("unexpected live gap", c.Dropped, c.Covered)
				}
				if epoch == "" {
					epoch = c.PosEpoch
					endpoint = logPos(1, 0)
				}
				if c.PosEpoch != epoch || c.Covered.Start != endpoint {
					t.Fatal("non-contiguous live range", c.PosEpoch, c.Covered, endpoint)
				}
				endpoint = c.Covered.End
				blocks = append(blocks, c)
				fromLive = append(fromLive, c.Lines...)
			case <-tick:
				t.Fatal("missing live rows")
			}
		}
	}
	paths = append(paths, path)
	texts := fileLines(t, paths)
	if len(texts) != len(fromLive) {
		t.Fatal(len(texts), len(fromLive))
	}
	sorted := slices.Clone(fromLive)
	slices.SortFunc(sorted, func(a, b protocol.LogLine) int { return strings.Compare(a.Pos, b.Pos) })
	for i, row := range sorted {
		if row.Text != texts[i] || row.Pos == "" || i > 0 && row.Pos <= sorted[i-1].Pos {
			t.Fatal("file order disagreement", i, row.ID)
		}
	}
	all := query(t, s, 1000, "", "", "")
	if all.PosEpoch != epoch || !reflect.DeepEqual(all.Lines, fromLive) || all.Covered == nil || all.Covered.End != endpoint {
		t.Fatal("history and live disagree", all.PosEpoch, all.Covered, endpoint)
	}
	verifyPositionPage(t, all, fromLive, func(protocol.LogLine) bool { return true })
	for _, c := range blocks {
		verifyPositionPage(t, protocol.LogsResult{Lines: c.Lines, Covered: c.Covered, PosEpoch: c.PosEpoch}, fromLive, func(protocol.LogLine) bool { return true })
	}
	// Independent expected filtered rows and small byte-budget pages.
	s.scanBytes = contextBytes + 7000
	for _, filter := range []string{"zebra", "absent-stress"} {
		match := func(l protocol.LogLine) bool {
			return (strings.Contains(l.Text, " [W] ") || strings.Contains(l.Text, " [E] ")) && strings.Contains(l.Text, filter)
		}
		var wanted, got []string
		for _, row := range fromLive {
			if match(row) {
				wanted = append(wanted, row.ID)
			}
		}
		c := ""
		for i := 0; i < 500; i++ {
			p := query(t, s, 3, c, "warn", filter)
			verifyPositionPage(t, p, fromLive, match)
			if len(p.Lines) == 3 && p.Covered.Start != p.Lines[0].Pos {
				t.Fatal("full page does not start at its oldest row", p.Covered)
			}
			for j := len(p.Lines) - 1; j >= 0; j-- {
				got = append(got, p.Lines[j].ID)
			}
			if p.NextCursor == "" {
				break
			}
			if c == p.NextCursor || i == 499 {
				t.Fatal("pagination stalled", c)
			}
			c = p.NextCursor
		}
		slices.Reverse(got)
		if !slices.Equal(got, wanted) {
			t.Fatal("unreturned records", filter, len(got), len(wanted))
		}
	}
	prev := query(t, s, 1, "", "", "")
	restarted := New(resolve)
	older := query(t, restarted, 1000, prev.NextCursor, "", "")
	if older.PosEpoch == epoch || len(older.Lines) != len(fromLive)-1 {
		t.Fatal("old cursor or new epoch invalid", older.PosEpoch, len(older.Lines))
	}
	if older.Lines[0].ID != fromLive[0].ID {
		t.Fatal("restart changed normal line ID")
	}
}

func TestLiveCoverageResumesAfterDroppedBurst(t *testing.T) {
	s, path, _ := fixture(t)
	put(t, path, "")
	s.poll = 5 * time.Millisecond
	out := testLogTail(t, s, "lost-pos")
	var text strings.Builder
	for i := 0; i < rate*2; i++ {
		fmt.Fprintf(&text, "burst row %04d\n", i)
	}
	appendTo(t, path, text.String())
	total := 0
	loss := 0
	timer := time.After(3 * time.Second)
	for total < rate*2 {
		select {
		case c := <-out:
			if c.Dropped > 0 && c.Covered != nil {
				t.Fatal("loss claimed coverage", c)
			}
			total += len(c.Lines) + c.Dropped
			loss += c.Dropped
		case <-timer:
			t.Fatal("lost burst accounting", total)
		}
	}
	if loss == 0 {
		t.Fatal("test did not hit limit")
	}
	time.Sleep(time.Second)
	appendTo(t, path, "after burst\n")
	select {
	case c := <-out:
		p := query(t, s, 1, "", "", "after burst")
		if c.Covered == nil || len(c.Lines) != 1 || c.Covered.Start != c.Lines[0].Pos || p.PosEpoch != c.PosEpoch || !reflect.DeepEqual(c.Lines, p.Lines) {
			t.Fatal(c, p)
		}
	case <-timer:
		t.Fatal("no coverage recovery")
	}
}

func TestPositionEpochRebasesWithoutChangingLiveIDOrMixingBlocks(t *testing.T) {
	s, path, _ := fixture(t)
	put(t, path, "original\n")
	before := query(t, s, 1, "", "", "")
	l := &live{ctx: t.Context(), posEpoch: before.PosEpoch}
	src := Source{Path: path}
	snapshot, err := s.snapshot(t.Context(), src)
	if err != nil {
		t.Fatal(err)
	}
	if err = l.read(t.Context(), snapshot, src); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if l.keep != nil {
			l.keep.Close()
		}
	}()
	oldFile := filepath.Join(filepath.Dir(path), "frp.20260102-000000.log")
	put(t, oldFile, "inserted old line\n")
	appendTo(t, path, "new active line\n")
	updated := query(t, s, 10, "", "", "")
	if updated.PosEpoch == before.PosEpoch || len(updated.Lines) != 3 || updated.Lines[0].Text != "inserted old line" || updated.Lines[0].Pos >= updated.Lines[1].Pos || updated.Lines[1].ID != before.Lines[0].ID {
		t.Fatal(updated)
	}
	snapshot, err = s.snapshot(t.Context(), src)
	if err != nil {
		t.Fatal(err)
	}
	if err = l.read(t.Context(), snapshot, src); err != nil {
		t.Fatal(err)
	}
	var chunks []protocol.LogChunk
	if err = l.flush("pos", func(_ context.Context, _ protocol.Type, p any) error {
		chunks = append(chunks, p.(protocol.LogChunk))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(chunks) != 1 || chunks[0].PosEpoch != updated.PosEpoch || chunks[0].Covered != nil || !reflect.DeepEqual(chunks[0].Lines, updated.Lines[2:]) {
		t.Fatal(chunks)
	}
	// Prune the just-rotated active file before the next poll. The older
	// archive has a newer ID generation but a lower positional rank.
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	put(t, path, "new after pruning active\n")
	snapshot, err = s.snapshot(t.Context(), src)
	if err != nil {
		t.Fatal(err)
	}
	if err = l.read(t.Context(), snapshot, src); err != nil {
		t.Fatal(err)
	}
	chunks = nil
	if err = l.flush("pos", func(_ context.Context, _ protocol.Type, p any) error {
		chunks = append(chunks, p.(protocol.LogChunk))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(chunks) != 1 || chunks[0].PosEpoch != updated.PosEpoch || len(chunks[0].Lines) != 1 || chunks[0].Lines[0].Text != "new after pruning active" {
		t.Fatal(chunks)
	}
	put(t, filepath.Join(filepath.Dir(path), indexName), "corrupted index")
	rebuilt := query(t, s, 10, "", "", "")
	if rebuilt.PosEpoch == updated.PosEpoch || len(rebuilt.Lines) != 2 {
		t.Fatal(rebuilt)
	}
	if rebuilt.Lines[0].Text != "inserted old line" || rebuilt.Lines[0].Pos >= rebuilt.Lines[1].Pos {
		t.Fatal(rebuilt)
	}
}

func TestPositionEpochOnRestartWithUnsavedIndex(t *testing.T) {
	s, path, resolve := fixture(t)
	put(t, path, "old\n")
	old := query(t, s, 3, "", "", "")
	s.writeIndex = func(string, index) error { return syscall.ENOSPC }
	if err := os.Rename(path, filepath.Join(filepath.Dir(path), "frp.20260102-000000.log")); err != nil {
		t.Fatal(err)
	}
	put(t, path, "new\n")
	p := query(t, s, 3, "", "", "")
	if p.PosEpoch != old.PosEpoch || len(p.Lines) != 2 || p.Covered == nil {
		t.Fatal(p)
	}
	restarted := New(resolve)
	restarted.writeIndex = func(string, index) error { return syscall.ENOSPC }
	q := query(t, restarted, 3, "", "", "")
	if q.PosEpoch == p.PosEpoch || len(q.Lines) != 2 || q.Covered == nil {
		t.Fatal(q)
	}
}

func TestCoverageUnknownUntilCompleteTailLocated(t *testing.T) {
	s, path, _ := fixture(t)
	s.scanBytes = contextBytes + 8000
	put(t, path, "complete\n"+strings.Repeat("x", 40000))
	c := ""
	for i := 0; i < 20; i++ {
		page := query(t, s, 10, c, "", "")
		if len(page.Lines) > 0 {
			if i == 0 || page.Covered == nil || page.Lines[0].Text != "complete" || page.Covered.End != logPos(1, int64(len("complete\n"))) {
				t.Fatal(page)
			}
			return
		}
		if page.Covered != nil || page.NextCursor == "" || page.NextCursor == c {
			t.Fatal(page)
		}
		c = page.NextCursor
	}
	t.Fatal("never found complete upper bound")
}

func TestPositionSubscriptionReconnectBackfillsOnlyThroughHistory(t *testing.T) {
	s, path, _ := fixture(t)
	s.poll = 5 * time.Millisecond
	put(t, path, "initial\n")
	first := testLogTail(t, s, "pre-disconnect")
	appendTo(t, path, "before disconnect\n")
	takeChunk := func(ch <-chan protocol.LogChunk) protocol.LogChunk {
		t.Helper()
		select {
		case c := <-ch:
			return c
		case <-time.After(3 * time.Second):
			t.Fatal("no live chunk")
			return protocol.LogChunk{}
		}
	}
	a := takeChunk(first)
	if a.Covered == nil || len(a.Lines) != 1 {
		t.Fatal(a)
	}
	s.Unsubscribe("pre-disconnect")
	appendTo(t, path, "while disconnected\n")
	second := testLogTail(t, s, "post-reconnect")
	appendTo(t, path, "after reconnect\n")
	b := takeChunk(second)
	page := query(t, s, 10, "", "", "")
	if b.PosEpoch != a.PosEpoch || b.PosEpoch != page.PosEpoch || b.Covered == nil || len(page.Lines) != 4 || len(b.Lines) != 1 || b.Lines[0].Pos != page.Lines[3].Pos || b.Covered.Start != b.Lines[0].Pos {
		t.Fatal(a, b, page)
	}
	gap := page.Lines[2]
	if gap.Pos < a.Covered.End || gap.Pos >= b.Covered.Start || gap.Text != "while disconnected" || page.Covered == nil || page.Covered.Start > gap.Pos || page.Covered.End <= gap.Pos {
		t.Fatal("disconnected line not recovered only by history", a, b, page)
	}
}
