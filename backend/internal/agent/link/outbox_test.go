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
	"github.com/dingding229/ZFrp/backend/internal/agent/state"
	"github.com/dingding229/ZFrp/backend/internal/node/nodetest"
)

func openTestOutbox(t *testing.T, dir string) *outbox {
	t.Helper()
	o, err := openOutbox(state.Dir(dir), slog.New(slog.DiscardHandler))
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
	var ids []string
	due := func(resend time.Duration) (got []string) {
		t.Helper()
		ids = nil
		for _, e := range o.due(resend) {
			v, err := protocol.Decode[protocol.StatsBatch](e)
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, e.ID)
			got = append(got, fmt.Sprintf("%s%d#%d", v.InstanceID, v.Proxies[0].TodayIn, v.Sequence))
		}
		return got
	}
	expect := func(why string, got []string, want ...string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Fatalf("%s: %v，期望 %v", why, got, want)
		}
	}
	put("a", "d1", "e1", 1)
	put("a", "d1", "e1", 2)
	put("b", "d1", "e1", 3)
	put("a", "d1", "e2", 4) // 重启前的最后一份保留
	put("a", "d2", "e2", 5) // 跨日前的最后一份保留
	put("a", "d2", "e2", 6)
	if err := os.WriteFile(filepath.Join(dir, "outbox", "bad.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	stream := o.last["a"].ID
	o = openTestOutbox(t, dir) // 重启后仍在

	expect("每个实例只发最早一份", due(time.Minute), "a2#2", "b3#1")
	expect("确认前不发后一份", due(time.Minute))
	put("a", "d2", "e2", 7)
	expect("未确认的重发", due(0), "a2#2", "b3#1")
	for _, want := range []string{"a4#3", "a7#6"} {
		for _, msgID := range ids {
			o.ack(msgID)
		}
		expect("确认后发下一份", due(time.Minute), want)
	}
	put("a", "d2", "e2", 8) // 前一份已发出，不合并
	expect("等待确认", due(time.Minute))
	o.ack(ids0(o))
	expect("确认后", due(time.Minute), "a8#7")
	o.ack(ids[0])
	if files, _ := os.ReadDir(filepath.Join(dir, "outbox")); len(files) != 0 {
		t.Fatalf("确认后残留 %d 个文件", len(files))
	}

	o = openTestOutbox(t, dir)
	put("a", "d2", "e2", 9)
	expect("全部确认并重启后序号继续", due(time.Minute), "a9#8")
	if o.last["a"].ID != stream || stream == "" || stream == o.last["b"].ID {
		t.Fatal("stream_id 应按实例区分且重启不变")
	}
}

func ids0(o *outbox) string { return o.items[0].Envelope.ID }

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
	at := func(name string, age time.Duration) journalEntry {
		return journalEntry{ID: name, FinishedAt: time.Now().Add(-age), Result: newResult(name, nil, nil)}
	}
	const day = 24 * time.Hour
	j.entries = []journalEntry{at("ancient", 38*day), at("reachable", 36*day)}
	for i := range journalKeep {
		j.entries = append(j.entries, at(fmt.Sprint(i), 38*day))
	}
	if err := j.save("new", newResult("new", nil, nil)); err != nil {
		t.Fatal(err)
	}
	if j, err = openJournal(path); err != nil {
		t.Fatal(err)
	}
	// 多出 3 条：删除其中超过 37 天的，仍可能重发的保留。
	if j.result("ancient") != nil || j.result("reachable") == nil || j.result("0") != nil || j.result("1") == nil || j.result("new") == nil {
		t.Fatal("清理范围不符")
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
