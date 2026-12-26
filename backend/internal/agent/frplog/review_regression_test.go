package frplog

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

func testLogTail(t *testing.T, s *Service, id string) <-chan protocol.LogChunk {
	t.Helper()
	out := make(chan protocol.LogChunk, 16)
	ack, err := s.Prepare(t.Context(), protocol.LogsSubscribe{InstanceID: "ins_test", SubscriptionID: id}, func(ctx context.Context, typ protocol.Type, p any) error {
		if typ != protocol.TypeLogChunk {
			return fmt.Errorf("unexpected message %s", typ)
		}
		select {
		case out <- p.(protocol.LogChunk):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	closeOnCleanup(t, s, id)
	ack(true)
	return out
}

func collectLogLines(t *testing.T, out <-chan protocol.LogChunk, n int) []protocol.LogLine {
	t.Helper()
	var rows []protocol.LogLine
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for len(rows) < n {
		select {
		case c := <-out:
			if c.Dropped != 0 {
				t.Fatalf("unexpected dropped lines: %d", c.Dropped)
			}
			rows = append(rows, c.Lines...)
		case <-timer.C:
			t.Fatalf("received %d/%d lines", len(rows), n)
		}
	}
	return rows
}

func TestCredentialIntervalsHistoryLiveAndSearch(t *testing.T) {
	_, path, _ := fixture(t)
	cases := []struct{ secret, raw, fragment, want string }{
		{"p@ss,word1234", "login token=p@ss,word1234 rejected", "word1234", "login token=[REDACTED] rejected"},
		{"two words77", "password: two words77", "words77", "password: [REDACTED]"},
		{"semi;colon88", "token: semi;colon88", "colon88", "token: [REDACTED]"},
		{"ab}cd99", "secret=ab}cd99", "cd99", "secret=[REDACTED]"},
		{`qu"ote66`, `token=qu"ote66`, "ote66", "token=[REDACTED]"},
		{"at@sign55", "http://user:at@sign55@host/x", "sign55", "http://[REDACTED]@host/x"},
		{"", "password=zz,yy11", "yy11", "password=[REDACTED]"},
		{"", "failed http://user:s@unk@host/x", "unk", "failed http://[REDACTED]@host/x"},
		{"to", "token=unlisted-secret76 failed", "secret76", "[REDACTED]ken=[REDACTED] failed"},
		{"", `external {\\\"secretKey\\\":\\\"layer-two77\\\"}`, "layer-two77", ""},
		{"", `external {\\\\\\\"accessToken\\\\\\\":\\\\\\\"layer-three78\\\\\\\"}`, "layer-three78", ""},
	}
	// The two-character known value is intended to overlap only the field name
	// in its own case; otherwise it would obscure token labels in all cases.
	for i, tt := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			s := New(func(context.Context, string) (Source, error) {
				return Source{Path: path, Secrets: []string{tt.secret}}, nil
			})
			s.poll = 5 * time.Millisecond
			put(t, path, "")
			live := testLogTail(t, s, "review-f1")
			appendTo(t, path, tt.raw+"\n")
			rows := collectLogLines(t, live, 1)
			hist := query(t, s, 2, "", "", "").Lines
			if !reflect.DeepEqual(rows, hist) {
				t.Fatal("historical and live redaction differ")
			}
			for _, row := range hist {
				if strings.Contains(row.Text, tt.fragment) || !strings.Contains(row.Text, redacted) || tt.want != "" && row.Text != tt.want {
					t.Fatalf("invalid redaction: %q", row.Text)
				}
			}
			if found := query(t, s, 2, "", "", tt.fragment); len(found.Lines) != 0 {
				t.Fatal("redacted secret is still searchable")
			}
		})
	}
}

func TestOversizeHeaderAndContinuationHistoryAndLive(t *testing.T) {
	s, path, _ := fixture(t)
	s.poll = 5 * time.Millisecond
	put(t, path, "2026-01-01 02:03:04 [I] before\n")
	live := testLogTail(t, s, "oversize-before")
	appendTo(t, path, "2026-01-01 02:03:05.123 [E] "+strings.Repeat("body ", 600)+"\ncontinued\n")
	rows := collectLogLines(t, live, 2)
	stamp, err := time.ParseInLocation("2006-01-02 15:04:05", "2026-01-01 02:03:05.123", time.Local)
	if err != nil {
		t.Fatal(err)
	}
	if rows[0].Text != oversized || rows[0].Level != "error" || rows[0].Time == nil || !rows[0].Time.Equal(stamp) || rows[1].Level != "error" || rows[1].Time != nil {
		t.Fatal(rows)
	}
	history := query(t, s, 10, "", "error", "").Lines
	if !reflect.DeepEqual(rows, history) {
		t.Fatal(rows, history)
	}
	newest := query(t, s, 1, "", "error", "")
	if len(newest.Lines) != 1 || newest.Lines[0].ID != rows[1].ID || newest.NextCursor == "" {
		t.Fatal(newest)
	}
	// Force seedContext by starting a subscription after the oversized header.
	late := testLogTail(t, s, "oversize-after")
	appendTo(t, path, "late continuation\n")
	got := collectLogLines(t, late, 1)
	if got[0].Level != "error" || !reflect.DeepEqual(got, query(t, s, 1, "", "error", "").Lines) {
		t.Fatal(got)
	}
}

func TestOversizeHeaderAfterMultiBudgetCursor(t *testing.T) {
	s, path, _ := fixture(t)
	initial := "2026-01-01 02:03:04 [I] before\n"
	huge := "2026-01-01 02:03:05 [E] " + strings.Repeat("x", 2*historyScanBytes) + "\n"
	put(t, path, initial+huge+"after\n")
	before := ""
	empty := 0
	var rows []protocol.LogLine
	for i := 0; i < 8; i++ {
		p := query(t, s, 4, before, "error", "")
		rows = append(rows, p.Lines...)
		if p.NextCursor == "" {
			break
		}
		if len(p.Lines) == 0 {
			empty++
		}
		if p.NextCursor == before {
			t.Fatal("stalled midline cursor")
		}
		before = p.NextCursor
	}
	if empty < 2 || len(rows) != 1 || rows[0].Text != oversized || rows[0].Time == nil || rows[0].Level != "error" {
		t.Fatal(empty, rows)
	}
	// Resume so near the start that the bytes before the cursor alone cannot
	// contain the timestamp; resolving the row must reread its head.
	parts := strings.Split(rows[0].ID, ".")
	mid := fmt.Sprintf("%s.%s.%x.%x", parts[0], parts[1], len(initial)+1, len(initial)+len(huge))
	again := query(t, s, 4, mid, "error", "").Lines
	if !reflect.DeepEqual(rows, again) {
		t.Fatal(rows, again)
	}
}

func TestIndexUnchangedRestartAndFullDisk(t *testing.T) {
	s, path, resolve := fixture(t)
	put(t, path, "old\n")
	old := query(t, s, 2, "", "", "").Lines[0]
	s = New(resolve)
	writes := 0
	s.writeIndex = func(string, index) error { writes++; return syscall.ENOSPC }
	if rows := query(t, s, 2, "", "", "").Lines; writes != 0 || len(rows) != 1 || rows[0].ID != old.ID {
		t.Fatal(writes, rows)
	}
	put(t, path, "replacement changes the generation\n")
	rows := query(t, s, 2, "", "", "").Lines
	if writes != 1 || len(rows) != 1 || rows[0].ID == old.ID {
		t.Fatal(writes, rows)
	}
	if again := query(t, s, 2, "", "", "").Lines; writes != 1 || !reflect.DeepEqual(rows, again) {
		t.Fatal(writes, again)
	}
	// New installations also retain a usable in-memory epoch while disk is full.
	_, newPath, newResolver := fixture(t)
	put(t, newPath, "new\n")
	s = New(newResolver)
	s.writeIndex = func(string, index) error { return syscall.EDQUOT }
	first := query(t, s, 2, "", "", "").Lines
	if next := query(t, s, 2, "", "", "").Lines; len(first) != 1 || !reflect.DeepEqual(first, next) {
		t.Fatal(first, next)
	}
}
