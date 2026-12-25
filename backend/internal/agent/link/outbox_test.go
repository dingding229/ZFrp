package link

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/node/nodetest"
)

func openTestOutbox(t *testing.T, dir string) *outbox {
	t.Helper()
	o, err := openOutbox(dir, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestOutboxStats(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	o := openTestOutbox(t, dir)
	put := func(instance, day, epoch string, in int64) {
		t.Helper()
		if err := o.putStats(protocol.StatsBatch{InstanceID: instance, ServerDay: day, Epoch: epoch, Proxies: []protocol.ProxySample{{TodayIn: in}}}); err != nil {
			t.Fatal(err)
		}
	}
	put("a", "d1", "e1", 1)
	put("a", "d1", "e1", 2)
	put("b", "d1", "e1", 3)
	put("a", "d1", "e2", 4) // 重启前的最后一份保留
	put("a", "d2", "e2", 5) // 跨日前的最后一份保留
	put("a", "d2", "e2", 6)
	if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	o = openTestOutbox(t, dir) // 重启后仍在
	var got []int64
	due := o.due(time.Minute)
	for _, e := range due {
		v, err := protocol.Decode[protocol.StatsBatch](e)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, v.Proxies[0].TodayIn)
	}
	if !slices.Equal(got, []int64{2, 3, 4, 6}) {
		t.Fatalf("%v", got)
	}
	if len(o.due(time.Minute)) != 0 || len(o.due(0)) != 4 {
		t.Fatal("未确认的消息应在间隔之后重发")
	}
	for _, e := range due {
		o.ack(e.ID)
	}
	if files, _ := os.ReadDir(dir); len(files) != 0 {
		t.Fatalf("确认后残留 %d 个文件", len(files))
	}
}

func TestOutboxEventLimit(t *testing.T) {
	t.Parallel()
	o := openTestOutbox(t, t.TempDir())
	for i := range maxEvents + 5 {
		if err := o.putEvent(protocol.Event{Type: fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	o.reconnected()
	due := o.due(time.Minute)
	first, _ := protocol.Decode[protocol.Event](due[0])
	last, _ := protocol.Decode[protocol.Event](due[len(due)-1])
	if len(due) != maxEvents || first.Type != "6" || last.Type != "agent.events_dropped" {
		t.Fatalf("%d 条，首条 %s，末条 %s", len(due), first.Type, last.Type)
	}
	o.reconnected()
	if n := len(o.due(0)); n != maxEvents {
		t.Fatalf("说明被重复添加: %d", n)
	}
}

// 离线期间的事件在重连后补发，经过 agent 重启也不丢失、不重复。
func TestOfflineEventsDelivered(t *testing.T) {
	t.Parallel()
	p := nodetest.New(t, nil)
	d := newDevice(t, p.URL, p.Code("a", ""), nil).start().online(p)
	p.Stop()
	for i := range 5 {
		d.link.Emit(protocol.Event{Level: protocol.LevelInfo, Type: "offline", Message: fmt.Sprint(i)})
	}
	d.stop()
	p.Start()
	d.start()
	eventually(t, "补发完成", func() bool {
		d.link.outbox.mu.Lock()
		defer d.link.outbox.mu.Unlock()
		return len(d.link.outbox.items) == 0
	})
	if n := countEvents(p, "offline"); n != 5 {
		t.Fatalf("事件数 %d", n)
	}
}

func TestJournal(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "commands.json")
	j, err := openJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-journalAge - time.Hour)
	for i := range journalKeep + 10 {
		r := newResult(fmt.Sprint(i), nil, nil)
		j.entries = append(j.entries, &journalEntry{ID: fmt.Sprint(i), StartedAt: old, Result: &r})
	}
	j.entries[0].Result = nil // 仍在执行的不清理
	recent := newResult("recent", nil, nil)
	j.entries[1] = &journalEntry{ID: "recent", StartedAt: time.Now(), Result: &recent} // 七天内的不清理
	if err := j.begin("new"); err != nil {
		t.Fatal(err)
	}
	if j.result("recent") == nil || j.find("0") == nil || j.find("2") != nil || j.find("11") == nil {
		t.Fatal("清理范围不符")
	}

	j, err = openJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	if r := j.result("new"); r == nil || r.Error == nil || r.Error.Code != protocol.ErrInterrupted || r.ReplyTo != "new" {
		t.Fatalf("%+v", r)
	}
	again, _ := openJournal(path)
	if again.result("new").ID != j.result("new").ID {
		t.Fatal("同一结果的消息 ID 应保持不变")
	}

	if err := os.WriteFile(path, []byte("["), 0o600); err != nil {
		t.Fatal(err)
	}
	if j, err := openJournal(path); j == nil || err == nil {
		t.Fatal("损坏时应报告错误但仍可继续")
	}
	if _, err := os.Stat(path + ".corrupt"); err != nil {
		t.Fatal("应保留损坏的文件")
	}
	// 目录不可写时不能开始执行。
	j = &journal{path: filepath.Join(path, "none", "x")}
	if err := j.begin("a"); err == nil || j.find("a") != nil {
		t.Fatal("写盘失败应拒绝开始")
	}
}

func TestBackoff(t *testing.T) {
	t.Parallel()
	var b backoff
	for _, base := range []time.Duration{1, 2, 4, 8, 16, 32, 60, 60} {
		base *= time.Second
		if d := b.next(defaultTiming); d < base/2 || d > base*3/2 {
			t.Fatalf("基准 %v，得到 %v", base, d)
		}
	}
}
