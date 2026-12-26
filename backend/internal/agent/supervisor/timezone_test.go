package supervisor

import (
	"os"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

func TestAdminKeepsProcessTimezoneUntilRestart(t *testing.T) {
	t.Setenv("TZ", "UTC")
	l := newLab(t)
	before, ok := l.Admin("ins_s")
	if !ok || before.Location == nil {
		t.Fatal("运行中的 frps 缺少时区")
	}
	t.Setenv("TZ", "Asia/Shanghai")
	same, ok := l.Admin("ins_s")
	if !ok || same.Epoch != before.Epoch || same.Location != before.Location {
		t.Fatal("未重启的 frps 改变了时区或时区指针")
	}
	l.control("ins_s", protocol.ActionRestart)
	after, ok := l.Admin("ins_s")
	if !ok || after.Epoch == before.Epoch || after.Location == nil || after.Location == before.Location {
		t.Fatal("重新启动的 frps 未绑定新时区")
	}
	_, offset := time.Date(2026, 1, 1, 0, 0, 0, 0, after.Location).Zone()
	if offset != 8*3600 {
		t.Fatalf("新 frps 的时区偏移为 %d，期望 +08:00", offset)
	}
	if again, ok := l.Admin("ins_s"); !ok || again.Location != after.Location {
		t.Fatal("同一进程再次读出的时区指针不同")
	}
}

func TestFallbackTimezoneDataPreservesDST(t *testing.T) {
	original, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	copy, err := time.LoadLocationFromTZData("test", localTimezoneData(original, now))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []time.Month{time.January, time.July} {
		at := time.Date(2026, m, 1, 0, 0, 0, 0, time.UTC)
		if got, want := at.In(copy).Format(time.RFC3339), at.In(original).Format(time.RFC3339); got != want {
			t.Fatalf("fallback: got %s, want %s", got, want)
		}
	}
}

func TestMissingLocaltimeOnlyQuietForUTC(t *testing.T) {
	missing := &os.PathError{Path: "/etc/localtime", Err: os.ErrNotExist}
	at := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	london, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	if !missingSystemUTC(missing, fixedUTC(time.UTC, at)) || missingSystemUTC(missing, fixedUTC(london, at)) {
		t.Fatal("only fixed UTC may silently fall back when /etc/localtime is missing")
	}
	for _, other := range []error{
		&os.PathError{Path: "/etc/localtime", Err: os.ErrPermission},
		&os.PathError{Path: "/not/a/timezone", Err: os.ErrNotExist},
	} {
		if missingSystemUTC(other, true) {
			t.Errorf("unexpectedly ignored %v", other)
		}
	}
}
